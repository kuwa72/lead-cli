// Package repoconfig loads per-repository lead settings from .lead.json
// strictly across a base-branch trust boundary (issue #349).
//
// Because an unmerged PR branch or dirty worktree could tamper with .lead.json
// to weaken guardrails or inject verify_cmd commands, LoadFromBase reads
// exclusively from git object storage on origin/<base> (falling back to local
// <base> then HEAD only when no origin remote is configured).
package repoconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/kuwa72/lead-cli/internal/adapters/agent"
	"github.com/kuwa72/lead-cli/internal/adapters/git"
)

const fileName = ".lead.json"

// Config holds repository-level lead settings from .lead.json.
type Config struct {
	VerifyCmd        string            `json:"verify_cmd,omitempty"`
	Parallel         int               `json:"parallel,omitempty"`
	ProtectedPaths   []string          `json:"protected_paths,omitempty"`
	HighRiskPaths    []string          `json:"high_risk_paths,omitempty"`
	MaxDiffFiles     int               `json:"max_diff_files,omitempty"`
	MaxDiffLines     int               `json:"max_diff_lines,omitempty"`
	ScenarioTimeout  string            `json:"scenario_timeout,omitempty"`
	AutoStartLowRisk *bool             `json:"auto_start_low_risk,omitempty"`
	Agents           map[string]string `json:"agents,omitempty"`
}

// ScenarioTimeoutDuration parses scenario_timeout as a positive Go duration.
// Empty returns (0, nil).
func (c Config) ScenarioTimeoutDuration() (time.Duration, error) {
	raw := strings.TrimSpace(c.ScenarioTimeout)
	if raw == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("repoconfig: scenario_timeout: %w", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("repoconfig: scenario_timeout must be positive, got %q", raw)
	}
	return d, nil
}

// SpecAgent returns the repository's spec agent override, or "".
func (c Config) SpecAgent() string { return strings.TrimSpace(c.Agents["spec"]) }

// ImplAgent returns the repository's impl agent override, or "".
func (c Config) ImplAgent() string { return strings.TrimSpace(c.Agents["impl"]) }

// ReviewAgent returns the repository's review agent override, or "".
func (c Config) ReviewAgent() string { return strings.TrimSpace(c.Agents["review"]) }

// Validate checks config field constraints.
func (c Config) Validate() error {
	if c.Parallel < 0 {
		return fmt.Errorf("repoconfig: parallel must not be negative, got %d", c.Parallel)
	}
	if c.MaxDiffFiles < 0 {
		return fmt.Errorf("repoconfig: max_diff_files must not be negative, got %d", c.MaxDiffFiles)
	}
	if c.MaxDiffLines < 0 {
		return fmt.Errorf("repoconfig: max_diff_lines must not be negative, got %d", c.MaxDiffLines)
	}
	if _, err := c.ScenarioTimeoutDuration(); err != nil {
		return err
	}
	for role, name := range c.Agents {
		switch role {
		case "spec", "impl", "review":
		default:
			return fmt.Errorf("repoconfig: unknown agent role %q (allowed: spec, impl, review)", role)
		}
		trimmed := strings.TrimSpace(name)
		if trimmed != "" && !agent.IsKnown(trimmed) {
			return fmt.Errorf("repoconfig: agents.%s: unknown agent %q (allowed: %s)",
				role, trimmed, strings.Join(agent.KnownAgents, ", "))
		}
	}
	return nil
}

// EffectiveParallel enforces min(globalParallel, repoParallel) when both are
// positive so a repository cannot raise concurrency above the user's global cap.
func EffectiveParallel(globalParallel, repoParallel int) int {
	if globalParallel > 0 && repoParallel > 0 {
		if repoParallel < globalParallel {
			return repoParallel
		}
		return globalParallel
	}
	if repoParallel <= 0 {
		return globalParallel
	}
	return repoParallel
}

// EffectiveAutoStartLowRisk enforces a one-way trust boundary: a repository
// cannot escalate a global false setting to true, though it may opt out.
func EffectiveAutoStartLowRisk(global bool, repo *bool) bool {
	if !global {
		return false
	}
	return repo == nil || *repo
}

// LoadFromBase reads .lead.json from the repository's base branch git object.
// It never reads from the working tree or an unmerged PR branch. When
// .lead.json does not exist on the resolved base ref (or repoDir is not a git
// repository), it returns (Config{}, false, nil).
func LoadFromBase(repoDir, baseBranch string) (Config, bool, error) {
	if strings.TrimSpace(repoDir) == "" {
		repoDir = "."
	}
	ref, ok := resolveTrustBaseRef(repoDir, baseBranch)
	if !ok {
		return Config{}, false, nil
	}
	spec := ref + ":" + fileName
	kind, err := gitOut(repoDir, "cat-file", "-t", spec)
	if err != nil || strings.TrimSpace(string(kind)) != "blob" {
		return Config{}, false, nil
	}
	raw, err := gitOut(repoDir, "show", spec)
	if err != nil {
		return Config{}, false, fmt.Errorf("repoconfig: read %s: %w", spec, err)
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return Config{}, false, fmt.Errorf("repoconfig: %s: %w", spec, err)
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, false, err
	}
	return cfg, true, nil
}

func resolveTrustBaseRef(repoDir, baseBranch string) (string, bool) {
	if out, err := gitOut(repoDir, "rev-parse", "--git-dir"); err != nil || len(bytes.TrimSpace(out)) == 0 {
		return "", false
	}
	base := strings.TrimSpace(baseBranch)
	if base == "" {
		base = git.New().ResolveDefaultBase(repoDir)
	}
	if url, err := gitOut(repoDir, "remote", "get-url", "origin"); err == nil && len(bytes.TrimSpace(url)) > 0 {
		if base == "" {
			base = "main"
		}
		remoteRef := "origin/" + base
		if sha, err := gitOut(repoDir, "rev-parse", "--verify", "--quiet", "refs/remotes/"+remoteRef); err != nil || len(bytes.TrimSpace(sha)) == 0 {
			return "", false
		}
		return remoteRef, true
	}
	if base != "" {
		if sha, err := gitOut(repoDir, "rev-parse", "--verify", "--quiet", "refs/heads/"+base); err == nil && len(bytes.TrimSpace(sha)) > 0 {
			return base, true
		}
	}
	if sha, err := gitOut(repoDir, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil && len(bytes.TrimSpace(sha)) > 0 {
		return "HEAD", true
	}
	return "", false
}

func gitOut(dir string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}
