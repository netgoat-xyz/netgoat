package wafl

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

type conformanceDataset struct {
	Type   DatasetType `json:"type"`
	Values []string    `json:"values"`
}

type conformanceCase struct {
	Name       string                     `json:"name"`
	Expression string                     `json:"expression"`
	Context    RequestContext             `json:"context"`
	Datasets   map[string]json.RawMessage `json:"datasets"`
	Expect     string                     `json:"expect"`
}

type conformanceFixture struct {
	LanguageVersion string               `json:"languageVersion"`
	Cases           []conformanceCase    `json:"cases"`
	Invalid         []conformanceInvalid `json:"invalid"`
}

type conformanceInvalid struct {
	Name       string   `json:"name"`
	Expression string   `json:"expression"`
	Rule       string   `json:"rule"`
	Errors     []string `json:"errors"`
	Suggestion string   `json:"suggestion"`
}

func loadConformanceFixture(t *testing.T) conformanceFixture {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "packages", "wafl", "conformance", "expressions.json"))
	if err != nil {
		t.Fatalf("read conformance fixture: %v", err)
	}
	var fixture conformanceFixture
	if err := json.Unmarshal(data, &fixture); err != nil {
		t.Fatalf("decode conformance fixture: %v", err)
	}
	if fixture.LanguageVersion != SupportedLanguageVersion {
		t.Fatalf("fixture language version %q, want %q", fixture.LanguageVersion, SupportedLanguageVersion)
	}
	return fixture
}

func TestConformanceValidCases(t *testing.T) {
	fixture := loadConformanceFixture(t)
	if len(fixture.Cases) == 0 {
		t.Fatal("conformance fixture has no valid cases")
	}

	for _, tc := range fixture.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			parsed := ParseExpression(tc.Expression)
			options := TypecheckOptions{}
			if len(tc.Datasets) > 0 {
				options.Datasets = make(map[string]DatasetDefinition, len(tc.Datasets))
				for name, raw := range tc.Datasets {
					var dataset conformanceDataset
					if err := json.Unmarshal(raw, &dataset); err != nil {
						t.Fatalf("decode dataset %q: %v", name, err)
					}
					options.Datasets[name] = DatasetDefinition{Name: name, Type: dataset.Type}
				}
			}
			checked := Typecheck(parsed.Expression, options)
			for _, d := range parsed.Diagnostics {
				if d.Severity == SeverityError {
					t.Fatalf("parse diagnostic: %s: %s", d.Code, d.Message)
				}
			}
			for _, d := range checked.Diagnostics {
				if d.Severity == SeverityError {
					t.Fatalf("typecheck diagnostic: %s: %s", d.Code, d.Message)
				}
			}

			evalOptions := EvalOptions{Datasets: map[string]RuntimeDataset{}}
			for name, raw := range tc.Datasets {
				var dataset conformanceDataset
				if err := json.Unmarshal(raw, &dataset); err != nil {
					t.Fatalf("decode runtime dataset %q: %v", name, err)
				}
				evalOptions.Datasets[name] = RuntimeDataset{Type: dataset.Type, Values: dataset.Values}
			}
			result := EvaluateExpression(checked.Typed, tc.Context, evalOptions)
			if result.Value.String() != tc.Expect {
				t.Fatalf("EvaluateExpression(%q, %v) = %s, want %s", tc.Expression, tc.Context, result.Value, tc.Expect)
			}
			// A traced evaluation must produce the same value.
			traced := EvaluateExpression(checked.Typed, tc.Context, EvalOptions{Datasets: evalOptions.Datasets, Trace: true})
			if traced.Value != result.Value {
				t.Fatalf("traced value %s differs from untraced %s", traced.Value, result.Value)
			}
		})
	}
}

func TestConformanceInvalidCases(t *testing.T) {
	fixture := loadConformanceFixture(t)
	if len(fixture.Invalid) == 0 {
		t.Fatal("conformance fixture has no invalid cases")
	}

	for _, tc := range fixture.Invalid {
		t.Run(tc.Name, func(t *testing.T) {
			var diagnostics []Diagnostic
			if tc.Expression != "" {
				parsed := ParseExpression(tc.Expression)
				diagnostics = append(diagnostics, parsed.Diagnostics...)
				checked := Typecheck(parsed.Expression, TypecheckOptions{})
				diagnostics = append(diagnostics, checked.Diagnostics...)
			} else {
				parsed := ParseRule(tc.Rule)
				diagnostics = append(diagnostics, parsed.Diagnostics...)
				if parsed.Expression != nil {
					checked := Typecheck(parsed.Expression, TypecheckOptions{})
					diagnostics = append(diagnostics, checked.Diagnostics...)
				}
				if parsed.Action != nil {
					diagnostics = append(diagnostics, ValidateAction(*parsed.Action, Span{})...)
				}
			}

			for _, expected := range tc.Errors {
				found := false
				for _, d := range diagnostics {
					if string(d.Code) == expected {
						found = true
						if tc.Suggestion != "" && d.Suggestion != "" && d.Suggestion != tc.Suggestion {
							t.Fatalf("diagnostic %s suggestion = %q, want %q", expected, d.Suggestion, tc.Suggestion)
						}
						break
					}
				}
				if !found {
					t.Fatalf("expected diagnostic %s, got %+v", expected, diagnostics)
				}
			}
			if tc.Suggestion != "" {
				found := false
				for _, d := range diagnostics {
					if d.Suggestion == tc.Suggestion {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("expected suggestion %q, got %+v", tc.Suggestion, diagnostics)
				}
			}
		})
	}
}
