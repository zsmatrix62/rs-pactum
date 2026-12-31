package engine_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

type replayManifest struct {
	SchemaVersion    int `json:"schema_version"`
	RedshiftBaseline struct {
		File         string `json:"file"`
		Repository   string `json:"repository"`
		Commit       string `json:"commit"`
		TotalEntries int    `json:"total_entries"`
	} `json:"redshift_baseline"`
	Scenarios []struct {
		ID       string   `json:"id"`
		Priority string   `json:"priority"`
		File     string   `json:"file"`
		Refs     []string `json:"refs"`
	} `json:"scenarios"`
}

func TestReplayManifestScenarios(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "replay", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest replayManifest
	if err := decodeStrictJSON(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	if manifest.SchemaVersion != 1 || len(manifest.Scenarios) == 0 {
		t.Fatalf("invalid manifest: %+v", manifest)
	}
	if manifest.RedshiftBaseline.Repository != "redshift-x" || manifest.RedshiftBaseline.Commit == "" || manifest.RedshiftBaseline.TotalEntries != 153 {
		t.Fatalf("invalid redshift baseline metadata: %+v", manifest.RedshiftBaseline)
	}
	if _, err := os.Stat(filepath.Join("..", "..", "testdata", "replay", manifest.RedshiftBaseline.File)); err != nil {
		t.Fatalf("missing redshift baseline file: %v", err)
	}
	for _, entry := range manifest.Scenarios {
		if entry.ID == "" || entry.File == "" || entry.Priority != "P0" && entry.Priority != "P1" {
			t.Fatalf("invalid scenario entry: %+v", entry)
		}
		path := filepath.Join("..", "..", "testdata", "replay", entry.File)
		sc := loadReplayScenario(t, path)
		if sc.ScenarioID != entry.ID {
			t.Fatalf("scenario id mismatch: manifest %q file %q", entry.ID, sc.ScenarioID)
		}
		t.Run(entry.ID, func(t *testing.T) {
			runReplayScenarioFile(t, path, sc)
		})
	}
}

func runReplayScenarioFile(t *testing.T, path string, sc replayScenario) {
	t.Helper()
	crashIdx, at, err := findCrashStep(sc)
	if err != nil {
		t.Fatal(err)
	}
	now := replayScenarioNow(t, sc)
	env := newReplayParentEnv(t, sc.ScenarioID, now)
	ctx := context.Background()
	if crashIdx < 0 {
		env.executeSteps(ctx, t, sc.Steps)
		return
	}
	keysDir := env.keysDir
	statePath := filepath.Join(t.TempDir(), "crash-state.json")
	cmd := exec.Command(os.Args[0], "-test.run=^TestReplayChildHelper$", "-test.v=false")
	cmd.Env = append(os.Environ(),
		"PACTUM_REPLAY_CHILD=1",
		"PACTUM_REPLAY_SCENARIO="+path,
		"PACTUM_REPLAY_CRASH_AT="+at,
		"PACTUM_REPLAY_STATE="+statePath,
		"PACTUM_REPLAY_KEYS_DIR="+keysDir,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	runErr := cmd.Run()
	if runErr == nil {
		t.Fatalf("crash child exited 0; hook %s was not reached\n%s", at, out.String())
	}
	var exitErr *exec.ExitError
	if !errors.As(runErr, &exitErr) || exitErr.ExitCode() != 86 {
		t.Fatalf("crash child failed unexpectedly: %v\n%s", runErr, out.String())
	}
	state := readCrashState(t, statePath)
	env.restoreCrashState(t, state)
	env.executeSteps(ctx, t, sc.Steps[crashIdx+1:])
}

func TestReplayChildHelper(t *testing.T) {
	if os.Getenv("PACTUM_REPLAY_CHILD") != "1" {
		t.Skip("replay child helper")
	}
	path := os.Getenv("PACTUM_REPLAY_SCENARIO")
	statePath := os.Getenv("PACTUM_REPLAY_STATE")
	at := os.Getenv("PACTUM_REPLAY_CRASH_AT")
	if path == "" || statePath == "" || at == "" {
		t.Fatal("missing replay child environment")
	}
	sc := loadReplayScenario(t, path)
	crashIdx, scenarioAt, err := findCrashStep(sc)
	if err != nil || crashIdx < 0 || scenarioAt != at {
		t.Fatalf("invalid crash scenario wiring: idx=%d at=%q want=%q err=%v", crashIdx, scenarioAt, at, err)
	}
	env := newReplayChildEnv(t, sc.ScenarioID, replayScenarioNow(t, sc))
	env.setCrashHook(t, at, statePath)
	ctx := context.Background()
	for i := 0; i < crashIdx; i++ {
		env.executeStep(ctx, t, sc.Steps[i], i)
	}
	t.Fatalf("crash point %s was not reached before crash step %d", at, crashIdx)
}
