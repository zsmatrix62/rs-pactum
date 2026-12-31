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
