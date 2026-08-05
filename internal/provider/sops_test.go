package provider

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appconfig "github.com/YewFence/yew-key/internal/config"
)

// fakeSops installs a sops stub on PATH that echoes the file it was given and
// records the SOPS_AGE_KEY it saw.
func fakeSops(t *testing.T, plaintext string) string {
	t.Helper()
	binDir := t.TempDir()
	keyLog := filepath.Join(t.TempDir(), "age-key")
	script := "#!/bin/sh\nprintf '%s' \"$SOPS_AGE_KEY\" > \"" + keyLog + "\"\ncat <<'YEWK_EOF'\n" + plaintext + "\nYEWK_EOF\n"
	if err := os.WriteFile(filepath.Join(binDir, "sops"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)
	for _, name := range ageKeyEnvNames {
		t.Setenv(name, "")
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	return keyLog
}

func sopsProfile(t *testing.T) appconfig.Profile {
	t.Helper()
	file := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(file, []byte("encrypted"), 0o600); err != nil {
		t.Fatal(err)
	}
	return appconfig.Profile{
		Name:     "work",
		Provider: "sops",
		Sops:     appconfig.SopsProfile{File: file},
		Env: []appconfig.EnvMapping{
			{RemoteKey: "DATABASE_URL", EnvName: "DATABASE_URL"},
			{RemoteKey: "OPENAI_API_KEY", EnvName: "OPENAI_KEY"},
		},
	}
}

func TestSopsFetchUsesExistingEnvironmentCredential(t *testing.T) {
	keyLog := fakeSops(t, "# comment\nDATABASE_URL=postgres://local\n\nOPENAI_API_KEY=sk-test\nUNUSED=x")
	t.Setenv("SOPS_AGE_KEY", "AGE-SECRET-KEY-EXISTING")
	stdin := strings.NewReader("AGE-SECRET-KEY-PROMPTED\n")
	stdout := new(bytes.Buffer)

	secrets, _, err := SopsProvider{Stdin: stdin, Stdout: stdout}.Fetch(context.Background(), sopsProfile(t))
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}

	if stdout.Len() != 0 {
		t.Fatalf("prompted despite an existing credential: %q", stdout.String())
	}
	if got := readFile(t, keyLog); got != "AGE-SECRET-KEY-EXISTING" {
		t.Fatalf("SOPS_AGE_KEY seen by sops = %q", got)
	}
	want := []Secret{
		{RemoteKey: "DATABASE_URL", EnvName: "DATABASE_URL", Value: "postgres://local"},
		{RemoteKey: "OPENAI_API_KEY", EnvName: "OPENAI_KEY", Value: "sk-test"},
	}
	if len(secrets) != len(want) {
		t.Fatalf("secrets = %#v", secrets)
	}
	for index, secret := range secrets {
		if secret.RemoteKey != want[index].RemoteKey || secret.EnvName != want[index].EnvName || secret.Value != want[index].Value {
			t.Fatalf("secret %d = %#v, want %#v", index, secret, want[index])
		}
	}
}

func TestSopsFetchPromptsWhenNoCredentialIsAvailable(t *testing.T) {
	keyLog := fakeSops(t, "DATABASE_URL=postgres://local\nOPENAI_API_KEY=sk-test")
	stdin := strings.NewReader("AGE-SECRET-KEY-PROMPTED\n")
	stdout := new(bytes.Buffer)

	if _, _, err := (SopsProvider{Stdin: stdin, Stdout: stdout}).Fetch(context.Background(), sopsProfile(t)); err != nil {
		t.Fatalf("fetch: %v", err)
	}

	if !strings.Contains(stdout.String(), "age private key") {
		t.Fatalf("missing prompt: %q", stdout.String())
	}
	if got := readFile(t, keyLog); got != "AGE-SECRET-KEY-PROMPTED" {
		t.Fatalf("SOPS_AGE_KEY seen by sops = %q", got)
	}
}

func TestSopsFetchPromotesAgeKeyToSopsAgeKey(t *testing.T) {
	keyLog := fakeSops(t, "DATABASE_URL=postgres://local\nOPENAI_API_KEY=sk-test")
	t.Setenv("AGE_KEY", "AGE-SECRET-KEY-FALLBACK")
	stdout := new(bytes.Buffer)

	if _, _, err := (SopsProvider{Stdin: strings.NewReader(""), Stdout: stdout}).Fetch(context.Background(), sopsProfile(t)); err != nil {
		t.Fatalf("fetch: %v", err)
	}

	if stdout.Len() != 0 {
		t.Fatalf("prompted despite AGE_KEY: %q", stdout.String())
	}
	if got := readFile(t, keyLog); got != "AGE-SECRET-KEY-FALLBACK" {
		t.Fatalf("SOPS_AGE_KEY seen by sops = %q", got)
	}
}

func TestSopsFetchFailsOnEmptyPromptedKey(t *testing.T) {
	fakeSops(t, "DATABASE_URL=postgres://local")

	_, _, err := SopsProvider{Stdin: strings.NewReader("\n"), Stdout: new(bytes.Buffer)}.Fetch(context.Background(), sopsProfile(t))
	if err == nil || !strings.Contains(err.Error(), "no age identity found") {
		t.Fatalf("error = %v", err)
	}
}

func TestParseDotenv(t *testing.T) {
	t.Parallel()

	remote, err := parseDotenv([]byte("# comment\n\nA=1\nB=line1\\nline2\nC=has=equals\nD=\n"), "file", "work")
	if err != nil {
		t.Fatalf("parseDotenv() error = %v", err)
	}
	want := map[string]string{"A": "1", "B": "line1\nline2", "C": "has=equals", "D": ""}
	if len(remote) != len(want) {
		t.Fatalf("parseDotenv() = %#v", remote)
	}
	for key, value := range want {
		if remote[key].Value != value {
			t.Fatalf("parseDotenv()[%q] = %q, want %q", key, remote[key].Value, value)
		}
	}

	if _, err := parseDotenv([]byte("NOEQUALS\n"), "file", "work"); err == nil {
		t.Fatalf("parseDotenv() expected error for a line without =")
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
