package testkit

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestRequirementTraceability(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "requirements.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		SchemaVersion int `json:"schema_version"`
		Requirements  []struct {
			ID    string   `json:"id"`
			Tests []string `json:"tests"`
		} `json:"requirements"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.SchemaVersion != 1 || len(doc.Requirements) == 0 {
		t.Fatal("invalid requirements document")
	}
	testNames := map[string]bool{}
	root := filepath.Join("..", "..")
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		for _, m := range regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+|Fuzz[A-Za-z0-9_]+)\(`).FindAllStringSubmatch(string(b), -1) {
			testNames[m[1]] = true
		}
		return nil
	})
	seen := map[string]bool{}
	for _, req := range doc.Requirements {
		if req.ID == "" || seen[req.ID] || len(req.Tests) == 0 {
			t.Fatalf("invalid or duplicate requirement: %+v", req)
		}
		seen[req.ID] = true
		for _, testName := range req.Tests {
			if !testNames[testName] {
				t.Fatalf("requirement %s maps to missing test %s", req.ID, testName)
			}
		}
	}
	manifestRaw, err := os.ReadFile(filepath.Join(root, "testdata", "replay", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		SchemaVersion int `json:"schema_version"`
		Scenarios     []struct {
			ID       string   `json:"id"`
			Priority string   `json:"priority"`
			File     string   `json:"file"`
			Refs     []string `json:"refs"`
		} `json:"scenarios"`
	}
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.SchemaVersion != 1 || len(manifest.Scenarios) < 16 {
		t.Fatalf("replay manifest incomplete: %+v", manifest)
	}
	scenarioIDs := map[string]bool{}
	crashScenarios := 0
	for _, sc := range manifest.Scenarios {
		if strings.HasPrefix(sc.ID, "crash_") {
			crashScenarios++
		}
		if sc.ID == "" || scenarioIDs[sc.ID] || sc.File == "" || len(sc.Refs) == 0 {
			t.Fatalf("invalid replay scenario: %+v", sc)
		}
		scenarioIDs[sc.ID] = true
		if sc.Priority != "P0" && sc.Priority != "P1" {
			t.Fatalf("invalid replay priority: %+v", sc)
		}
		if _, err := os.Stat(filepath.Join(root, "testdata", "replay", sc.File)); err != nil {
			t.Fatalf("replay scenario %s missing file: %v", sc.ID, err)
		}
		for _, ref := range sc.Refs {
			if !seen[ref] {
				t.Fatalf("replay scenario %s references unknown requirement %s", sc.ID, ref)
			}
		}
	}
	if crashScenarios < 10 {
		t.Fatalf("replay manifest must include subprocess crash scenarios, got %d", crashScenarios)
	}
}

func TestRedshiftBaselineMappingGate(t *testing.T) {
	root := filepath.Join("..", "..")
	raw, err := os.ReadFile(filepath.Join(root, "testdata", "replay", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Scenarios []struct {
			ID string `json:"id"`
		} `json:"scenarios"`
		RedshiftBaseline struct {
			File         string `json:"file"`
			Repository   string `json:"repository"`
			Commit       string `json:"commit"`
			TotalEntries int    `json:"total_entries"`
		} `json:"redshift_baseline"`
	}
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.RedshiftBaseline.Repository != "redshift-x" || len(manifest.RedshiftBaseline.Commit) != 40 || manifest.RedshiftBaseline.TotalEntries != 153 {
		t.Fatalf("invalid baseline metadata: %+v", manifest.RedshiftBaseline)
	}
	scenarios := map[string]bool{}
	for _, sc := range manifest.Scenarios {
		scenarios[sc.ID] = true
	}
	baseRaw, err := os.ReadFile(filepath.Join(root, "testdata", "replay", manifest.RedshiftBaseline.File))
	if err != nil {
		t.Fatal(err)
	}
	var baseline struct {
		SchemaVersion int `json:"schema_version"`
		Source        struct {
			Repository   string `json:"repository"`
			Commit       string `json:"commit"`
			SourceFile   string `json:"source_file"`
			TotalEntries int    `json:"total_entries"`
		} `json:"source"`
		Entries []struct {
			ID              string   `json:"id"`
			Category        string   `json:"category"`
			Name            string   `json:"name"`
			SourceStatus    string   `json:"source_status"`
			Status          string   `json:"status"`
			PactumScenarios []string `json:"pactum_scenarios"`
			Difference      string   `json:"difference"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(baseRaw, &baseline); err != nil {
		t.Fatal(err)
	}
	if baseline.SchemaVersion != 1 || baseline.Source.Repository != "redshift-x" || baseline.Source.Commit != manifest.RedshiftBaseline.Commit || baseline.Source.TotalEntries != 153 {
		t.Fatalf("invalid baseline source: %+v", baseline.Source)
	}
	seen := map[string]bool{}
	mapped, diffs, pending := 0, 0, 0
	for _, e := range baseline.Entries {
		if e.ID == "" || seen[e.ID] || e.Category == "" || e.Name == "" || e.SourceStatus == "" {
			t.Fatalf("invalid baseline entry: %+v", e)
		}
		seen[e.ID] = true
		switch e.Status {
		case "mapped":
			mapped++
			if len(e.PactumScenarios) == 0 {
				t.Fatalf("mapped entry %s lacks pactum scenarios", e.ID)
			}
			for _, sid := range e.PactumScenarios {
				if !scenarios[sid] {
					t.Fatalf("entry %s references unknown replay scenario %s", e.ID, sid)
				}
			}
		case "intentional_difference":
			diffs++
			if strings.TrimSpace(e.Difference) == "" {
				t.Fatalf("intentional difference %s lacks explanation", e.ID)
			}
		case "pending":
			pending++
		default:
			t.Fatalf("entry %s has invalid status %q", e.ID, e.Status)
		}
	}
	if len(seen) != 153 || len(baseline.Entries) != 153 {
		t.Fatalf("baseline entries = %d unique=%d, want 153", len(baseline.Entries), len(seen))
	}
	if pending != 0 {
		t.Fatalf("baseline has %d pending entries; CI gate requires 0", pending)
	}
	if mapped == 0 || diffs == 0 {
		t.Fatalf("baseline mapping incomplete: mapped=%d differences=%d", mapped, diffs)
	}
}
