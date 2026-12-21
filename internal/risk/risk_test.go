package risk

import (
	"reflect"
	"slices"
	"strings"
	"testing"
)

const validLowRiskBody = `## Mode
implement

## Goal
Add a helper to format durations in human-readable form.

## Scope
internal/util/format.go

## Non-goals
No CLI flag changes.

## Acceptance criteria
- [ ] ` + "`go test ./internal/util/...`" + ` passes

## シナリオ
1. ` + "`go test ./internal/util/...`" + ` を実行して exit 0 を確認する

## Open questions
none
`

func TestAssess_RulesAndFailClosed(t *testing.T) {
	cases := []struct {
		name      string
		in        Input
		wantRisk  string
		wantAuto  bool
		wantPaths []string
		wantSub   string
	}{
		{
			name: "clean low-risk issue auto-starts",
			in: Input{
				Title: "feat(util): format duration",
				Body:  validLowRiskBody,
			},
			wantRisk: RiskLow,
			wantAuto: true,
		},
		{
			name: "prose mentioning auth/secret/migration words does not false-positive",
			in: Input{
				Title: "docs(ui): explain authentication and migration concepts",
				Body: strings.Replace(validLowRiskBody,
					"Add a helper to format durations in human-readable form.",
					"Explain author guidelines, secret management concepts, authentication strategy, and dockerfile basics in plain prose.",
					1),
			},
			wantRisk: RiskLow,
			wantAuto: true,
		},
		{
			name: "missing required sections fails closed to risk:b",
			in: Input{
				Title: "feat(util): incomplete",
				Body:  "## Goal\nDo something without acceptance criteria or scenario.\n",
			},
			wantRisk: RiskHigh,
			wantAuto: false,
			wantSub:  "構造不備",
		},
		{
			name: "existing risk:b label respected when not ignored",
			in: Input{
				Title:  "feat(util): format duration",
				Body:   validLowRiskBody,
				Labels: []string{"needs-review", "risk:b"},
			},
			wantRisk: RiskHigh,
			wantAuto: false,
			wantSub:  "risk:b",
		},
		{
			name: "existing risk:b label ignored on re-assessment",
			in: Input{
				Title:                   "feat(util): format duration",
				Body:                    validLowRiskBody,
				Labels:                  []string{"needs-review", "risk:b"},
				IgnoreExistingRiskLabel: true,
			},
			wantRisk: RiskLow,
			wantAuto: true,
		},
		{
			name: "mode research is risk:b",
			in: Input{
				Title: "research(cli): evaluate options",
				Body:  strings.Replace(validLowRiskBody, "implement", "research", 1),
			},
			wantRisk: RiskHigh,
			wantAuto: false,
			wantSub:  "Mode",
		},
		{
			name: "mode docs is risk:b",
			in: Input{
				Title: "docs: update guide",
				Body:  strings.Replace(validLowRiskBody, "implement", "docs", 1),
			},
			wantRisk: RiskHigh,
			wantAuto: false,
			wantSub:  "docs",
		},
		{
			name: "open questions with HTML comment only counts as empty",
			in: Input{
				Title: "feat(util): format duration",
				Body:  strings.Replace(validLowRiskBody, "none", "<!-- 判断が必要な点。なければ none -->", 1),
			},
			wantRisk: RiskLow,
			wantAuto: true,
		},
		{
			name: "open questions with Japanese なし counts as resolved",
			in: Input{
				Title: "feat(util): format duration",
				Body:  strings.Replace(validLowRiskBody, "none", "なし", 1),
			},
			wantRisk: RiskLow,
			wantAuto: true,
		},
		{
			name: "unresolved open questions fails closed",
			in: Input{
				Title: "feat(util): format duration",
				Body:  strings.Replace(validLowRiskBody, "none", "- Should we round up or down?", 1),
			},
			wantRisk: RiskHigh,
			wantAuto: false,
			wantSub:  "Open questions",
		},
		{
			name: "protected path mention in body (backtick)",
			in: Input{
				Title: "feat(ci): tweak workflow",
				Body:  strings.Replace(validLowRiskBody, "internal/util/format.go", "`AGENTS.md` and `.github/workflows/ci.yml`", 1),
			},
			wantRisk:  RiskHigh,
			wantAuto:  false,
			wantPaths: []string{"AGENTS.md", ".github/workflows/ci.yml"},
			wantSub:   "保護パス",
		},
		{
			name: "protected path mention in title",
			in: Input{
				Title: "chore: update .lead.json defaults",
				Body:  validLowRiskBody,
			},
			wantRisk:  RiskHigh,
			wantAuto:  false,
			wantPaths: []string{".lead.json"},
			wantSub:   "保護パス",
		},
		{
			name: "high-risk path mention in body",
			in: Input{
				Title: "fix(token): handle expiry",
				Body:  strings.Replace(validLowRiskBody, "internal/util/format.go", "internal/auth/token.go, db/migrations/002.sql, infra/main.tf", 1),
			},
			wantRisk:  RiskHigh,
			wantAuto:  false,
			wantPaths: []string{"internal/auth/token.go", "db/migrations/002.sql", "infra/main.tf"},
			wantSub:   "高リスクパス",
		},
		{
			name: "extra repo protected and high-risk paths",
			in: Input{
				Title:          "feat(pay): adjust checkout",
				Body:           strings.Replace(validLowRiskBody, "internal/util/format.go", "payments/stripe.go and deploy/prod.yaml and `Makefile`", 1),
				ProtectedPaths: []string{"deploy/", "Makefile"},
				HighRiskPaths:  []string{"payments/*"},
			},
			wantRisk:  RiskHigh,
			wantAuto:  false,
			wantPaths: []string{"payments/stripe.go", "deploy/prod.yaml", "Makefile"},
		},
		{
			name: "destructive keyword breaking change",
			in: Input{
				Title: "feat(api): breaking change to response format",
				Body:  validLowRiskBody,
			},
			wantRisk: RiskHigh,
			wantAuto: false,
			wantSub:  "breaking change",
		},
		{
			name: "destructive keyword drop table",
			in: Input{
				Title: "chore(db): clean old table",
				Body:  strings.Replace(validLowRiskBody, "Add a helper to format durations in human-readable form.", "Run DROP TABLE legacy_sessions in prod.", 1),
			},
			wantRisk: RiskHigh,
			wantAuto: false,
			wantSub:  "drop table",
		},
		{
			name: "destructive keyword schema migration",
			in: Input{
				Title: "feat(db): schema migration for users",
				Body:  validLowRiskBody,
			},
			wantRisk: RiskHigh,
			wantAuto: false,
			wantSub:  "schema migration",
		},
		{
			name: "destructive keyword delete production",
			in: Input{
				Title: "ops: delete production snapshots",
				Body:  validLowRiskBody,
			},
			wantRisk: RiskHigh,
			wantAuto: false,
			wantSub:  "delete production",
		},
		{
			name: "URL containing auth does not false-positive",
			in: Input{
				Title: "docs: link upstream issue",
				Body:  strings.Replace(validLowRiskBody, "Add a helper to format durations in human-readable form.", "See https://github.com/acme/auth-service/issues/42 for background.", 1),
			},
			wantRisk: RiskLow,
			wantAuto: true,
		},
		{
			name: "japanese punctuation around path still extracts",
			in: Input{
				Title: "chore: update installer",
				Body:  strings.Replace(validLowRiskBody, "internal/util/format.go", "対象はinstall.sh。", 1),
			},
			wantRisk:  RiskHigh,
			wantAuto:  false,
			wantPaths: []string{"install.sh"},
		},
		{
			name: "dockerfile bare token inside backticks matches",
			in: Input{
				Title: "build: update container",
				Body:  strings.Replace(validLowRiskBody, "internal/util/format.go", "`Dockerfile`", 1),
			},
			wantRisk:  RiskHigh,
			wantAuto:  false,
			wantPaths: []string{"Dockerfile"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Assess(tc.in)
			if got.Risk != tc.wantRisk {
				t.Errorf("Risk = %q, want %q (reasons=%v paths=%v)", got.Risk, tc.wantRisk, got.Reasons, got.MatchedPaths)
			}
			if got.AutoStart != tc.wantAuto {
				t.Errorf("AutoStart = %v, want %v (reasons=%v paths=%v)", got.AutoStart, tc.wantAuto, got.Reasons, got.MatchedPaths)
			}
			if tc.wantPaths != nil {
				gotSorted := slices.Clone(got.MatchedPaths)
				wantSorted := slices.Clone(tc.wantPaths)
				slices.Sort(gotSorted)
				slices.Sort(wantSorted)
				if !reflect.DeepEqual(gotSorted, wantSorted) {
					t.Errorf("MatchedPaths = %v, want %v", got.MatchedPaths, tc.wantPaths)
				}
			}
			if tc.wantSub != "" {
				joined := strings.ToLower(strings.Join(got.Reasons, "\n"))
				if !strings.Contains(joined, strings.ToLower(tc.wantSub)) {
					t.Errorf("Reasons = %v, want substring %q", got.Reasons, tc.wantSub)
				}
			}
			if tc.wantAuto && len(got.Reasons) != 0 {
				t.Errorf("low-risk assessment should have no reasons, got %v", got.Reasons)
			}
		})
	}
}

func TestFormatComment(t *testing.T) {
	a := Assessment{
		Risk:         RiskHigh,
		AutoStart:    false,
		Reasons:      []string{"保護パスへの言及があります: AGENTS.md"},
		MatchedPaths: []string{"AGENTS.md"},
	}
	comment := FormatComment(a)
	for _, want := range []string{"risk:b", "AGENTS.md", "lead ready", CommentMarker} {
		if !strings.Contains(comment, want) {
			t.Errorf("FormatComment missing %q:\n%s", want, comment)
		}
	}
}

func TestGuardedAndHighRiskFiles(t *testing.T) {
	files := []string{"internal/auth/jwt.go", "AGENTS.md", ".lead.json", "deploy/app.yaml", "payments/charge.go", "internal/util/x.go"}
	if got := GuardedFiles(files, "deploy/"); !reflect.DeepEqual(got, []string{"AGENTS.md", ".lead.json", "deploy/app.yaml"}) {
		t.Errorf("GuardedFiles = %v", got)
	}
	if got := HighRiskFiles(files, []string{"payments/*"}); !reflect.DeepEqual(got, []string{"internal/auth/jwt.go", "payments/charge.go"}) {
		t.Errorf("HighRiskFiles = %v", got)
	}
}
