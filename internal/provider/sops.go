package provider

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	appconfig "github.com/YewFence/yew-key/internal/config"
	"golang.org/x/term"
)

// sopsAgeKeyEnv is the variable the sops CLI reads the age identity from.
const sopsAgeKeyEnv = "SOPS_AGE_KEY"

// ageKeyEnvNames are inspected in order when looking for an age identity that
// the surrounding environment already provides.
var ageKeyEnvNames = []string{sopsAgeKeyEnv, "SOPS_AGE_KEY_FILE", "SOPS_AGE_KEY_CMD", "AGE_KEY"}

type SopsProvider struct {
	Stdin  io.Reader
	Stdout io.Writer
}

func (sops SopsProvider) Fetch(ctx context.Context, profile appconfig.Profile) ([]Secret, SyncCursor, error) {
	file, err := sopsFilePath(profile)
	if err != nil {
		return nil, SyncCursor{}, err
	}

	binary, err := exec.LookPath("sops")
	if err != nil {
		return nil, SyncCursor{}, fmt.Errorf("sops executable not found in PATH, install sops to sync profile %q: %w", profile.Name, err)
	}

	extraEnv, err := sops.ageEnv(profile)
	if err != nil {
		return nil, SyncCursor{}, err
	}

	command := exec.CommandContext(ctx, binary, "--decrypt", "--input-type", "dotenv", "--output-type", "dotenv", file)
	command.Env = append(os.Environ(), extraEnv...)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			return nil, SyncCursor{}, fmt.Errorf("decrypt sops file %s for profile %q: %w", file, profile.Name, err)
		}
		return nil, SyncCursor{}, fmt.Errorf("decrypt sops file %s for profile %q: %w: %s", file, profile.Name, err, detail)
	}

	remote, err := parseDotenv(stdout.Bytes(), file, profile.Name)
	if err != nil {
		return nil, SyncCursor{}, err
	}
	secrets, err := applyMappings(profile, remote)
	if err != nil {
		return nil, SyncCursor{}, err
	}
	return secrets, SyncCursor{}, nil
}

// ageEnv returns the extra child-process environment entries needed to decrypt.
// It stays empty whenever the surrounding environment or the default sops age
// key file already provides an identity; only a key typed at the prompt is
// injected, and it never leaves this process's memory.
func (sops SopsProvider) ageEnv(profile appconfig.Profile) ([]string, error) {
	for _, name := range ageKeyEnvNames {
		value := strings.TrimSpace(os.Getenv(name))
		if value == "" {
			continue
		}
		if name == "AGE_KEY" {
			return []string{sopsAgeKeyEnv + "=" + value}, nil
		}
		return nil, nil
	}
	if defaultAgeKeyFileExists() {
		return nil, nil
	}

	key, err := sops.promptAgeKey(profile)
	if err != nil {
		return nil, err
	}
	return []string{sopsAgeKeyEnv + "=" + key}, nil
}

func (sops SopsProvider) promptAgeKey(profile appconfig.Profile) (string, error) {
	missing := fmt.Errorf("no age identity found for profile %q, set %s or SOPS_AGE_KEY_FILE before running sync", profile.Name, sopsAgeKeyEnv)
	if sops.Stdin == nil || sops.Stdout == nil {
		return "", missing
	}

	if _, err := fmt.Fprintf(sops.Stdout, "age private key for profile %s (not stored): ", profile.Name); err != nil {
		return "", err
	}

	var key string
	if file, ok := sops.Stdin.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		raw, err := term.ReadPassword(int(file.Fd()))
		if _, printErr := fmt.Fprintln(sops.Stdout); printErr != nil {
			return "", printErr
		}
		if err != nil {
			return "", fmt.Errorf("read age private key: %w", err)
		}
		key = string(raw)
	} else {
		line, err := bufio.NewReader(sops.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return "", fmt.Errorf("read age private key: %w", err)
		}
		key = line
	}

	key = strings.TrimSpace(key)
	if key == "" {
		return "", missing
	}
	return key, nil
}

func defaultAgeKeyFileExists() bool {
	dir, err := os.UserConfigDir()
	if err != nil {
		return false
	}
	info, err := os.Stat(filepath.Join(dir, "sops", "age", "keys.txt"))
	return err == nil && !info.IsDir()
}

func sopsFilePath(profile appconfig.Profile) (string, error) {
	file := strings.TrimSpace(profile.Sops.File)
	if file == "" {
		return "", fmt.Errorf("profile %q is missing sops file", profile.Name)
	}
	if file == "~" || strings.HasPrefix(file, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand %q for profile %q: %w", file, profile.Name, err)
		}
		file = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(file, "~"), "/"))
	}
	absolute, err := filepath.Abs(file)
	if err != nil {
		return "", fmt.Errorf("resolve sops file %q for profile %q: %w", file, profile.Name, err)
	}
	if _, err := os.Stat(absolute); err != nil {
		return "", fmt.Errorf("read sops file %s for profile %q: %w", absolute, profile.Name, err)
	}
	return absolute, nil
}

// parseDotenv mirrors the sops dotenv store: values are kept verbatim, quotes
// included, and a literal \n stands for a newline.
func parseDotenv(data []byte, file string, profileName string) (map[string]Secret, error) {
	remote := map[string]Secret{}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for lineNumber := 1; scanner.Scan(); lineNumber++ {
		line := strings.TrimSuffix(scanner.Text(), "\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" {
			return nil, fmt.Errorf("sops file %s for profile %q has an invalid dotenv line %d", file, profileName, lineNumber)
		}
		remote[key] = Secret{
			RemoteKey: key,
			Value:     strings.ReplaceAll(value, `\n`, "\n"),
			Source:    file,
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read decrypted output of %s for profile %q: %w", file, profileName, err)
	}
	return remote, nil
}
