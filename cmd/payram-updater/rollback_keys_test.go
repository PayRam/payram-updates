package main

import (
	"strings"
	"testing"

	"github.com/payram/payram-updater/internal/container"
	"github.com/payram/payram-updater/internal/manifest"
)

type silentLog struct{}

func (silentLog) Printf(string, ...interface{}) {}

func TestWithInstallKey_ReplacesAnyOldValueExactlyOnce(t *testing.T) {
	got := withInstallKey([]string{"A=1", "AES_KEY=stale", "B=2", "AES_KEY=stale2"}, "fresh")
	count, value := 0, ""
	for _, pair := range got {
		if strings.HasPrefix(pair, "AES_KEY=") {
			count++
			value = pair
		}
	}
	if count != 1 || value != "AES_KEY=fresh" || len(got) != 3 {
		t.Errorf("got %v", got)
	}
}

// A rollback to a release that reads the key from the environment hands the
// key over through docker's own environment, never on a command line.
func TestRollbackToV312_KeyTravelsInTheEnvironmentNeverInArguments(t *testing.T) {
	state := &container.RuntimeState{
		Name:             "/payram",
		Image:            "payramapp/payram:3.13.0",
		Env:              withInstallKey([]string{"CUSTOM=1"}, "key-from-the-file"),
		InstallKeyInFile: false, // the rollback path clears it for an older target
	}
	spec, err := container.NewDockerRunBuilder(silentLog{}).BuildContainerSpec(state, &manifest.Manifest{Image: manifest.Image{Repo: "payramapp/payram"}}, "3.12.0")
	if err != nil {
		t.Fatal(err)
	}
	foundEnv := false
	for _, pair := range spec.Env {
		if pair == "AES_KEY=key-from-the-file" {
			foundEnv = true
		}
	}
	if !foundEnv {
		t.Errorf("the older version must get AES_KEY in the environment: %v", spec.Env)
	}
	for _, arg := range spec.CreateArgs("payram") {
		if strings.Contains(arg, "key-from-the-file") {
			t.Errorf("the key is on the docker command line: %q", arg)
		}
	}
}
