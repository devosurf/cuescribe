package cli

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/devosurf/cuescribe/internal/config"
)

func TestDoctorCountsOnlyFailedChecks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake shell executable uses /bin/sh")
	}
	for _, tc := range []struct {
		name     string
		enabled  bool
		strict   bool
		broken   bool
		fix      string
		failures int
	}{
		{name: "healthy cookies", enabled: true},
		{name: "disabled cookies warning"},
		{name: "disabled cookies strict", strict: true, failures: 1},
		{name: "cookie access failure", enabled: true, broken: true, failures: 1},
		{name: "noninteractive flag", enabled: true, broken: true, fix: "--fix", failures: 1},
		{name: "noninteractive argument", enabled: true, broken: true, fix: "fix", failures: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			binDir := t.TempDir()
			t.Setenv("PATH", binDir)
			for _, name := range []string{"yt-dlp", "ffmpeg", "ffprobe", "whisper-cli"} {
				writeFakeExecutable(t, filepath.Join(binDir, name), "#!/bin/sh\nexit 0\n")
			}
			if tc.broken {
				writeFakeExecutable(t, filepath.Join(binDir, "yt-dlp"), `#!/bin/sh
echo 'Extracting cookies from chrome'
echo 'ERROR: could not find chrome cookies database in "/private/profile/path"' >&2
exit 1
`)
			}
			paths := config.PathsForHome(home)
			cfg := config.Default(paths)
			cfg.Model = config.ModelConfig{Name: "local-fixture", Path: filepath.Join(home, "model.bin")}
			if err := os.WriteFile(cfg.Model.Path, []byte("fixture"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg.Cookies = config.CookieConfig{Enabled: tc.enabled, Browser: "chrome", Profile: "Profile 2"}
			if err := config.Save(paths.ConfigFile, cfg); err != nil {
				t.Fatal(err)
			}
			if err := config.SaveInstallState(paths.InstallFile, config.InstallState{Version: "fixture"}); err != nil {
				t.Fatal(err)
			}
			cmd := NewRootCommand()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			input, err := os.Open(os.DevNull)
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			cmd.SetIn(input)
			args := []string{"doctor"}
			if tc.fix != "" {
				args = append(args, tc.fix)
			}
			if tc.strict {
				args = append(args, "--strict")
			}
			cmd.SetArgs(args)
			err = cmd.Execute()
			wantFailures := tc.failures
			if runtime.GOOS != "darwin" || runtime.GOARCH != "arm64" {
				wantFailures++
			}
			if wantFailures == 0 {
				if err != nil {
					t.Fatalf("healthy doctor failed: %v\n%s", err, &out)
				}
			} else if err == nil || err.Error() != fmt.Sprintf("doctor found %d error(s)", wantFailures) {
				t.Fatalf("doctor error = %v, want %d failures\n%s", err, wantFailures, &out)
			}
			if !tc.enabled {
				want := "warn  cookies: disabled"
				if tc.strict {
					want = "error cookies: disabled"
				}
				if !strings.Contains(out.String(), want) {
					t.Fatalf("want %q in %s", want, &out)
				}
			}
			if tc.broken && !strings.Contains(out.String(), "could not find chrome cookies database") {
				t.Fatalf("doctor discarded the cookie access cause: %s", &out)
			}
			if tc.fix != "" && !strings.Contains(out.String(), "interactive terminal") {
				t.Fatalf("doctor ignored repair request: %s", &out)
			}
			for _, noise := range []string{"exit status", "/private/profile/path", "Extracting cookies", "--profile Default", "configure YouTube browser cookies now?"} {
				if strings.Contains(out.String(), noise) {
					t.Fatalf("doctor printed %q: %s", noise, &out)
				}
			}
		})
	}
}

func TestPromptChromeProfileDoesNotOfferBlankWhenNoneFound(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	cmd := NewRootCommand()
	var out bytes.Buffer
	cmd.SetOut(&out)
	_, err := promptChromeProfile(cmd, bufio.NewReader(strings.NewReader("\n")))
	if err == nil || !strings.Contains(err.Error(), "no Chrome profiles") || !strings.Contains(err.Error(), "chrome://version") {
		t.Fatalf("missing profile guidance: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("offered an unusable default: %s", &out)
	}
}

func TestPromptChromeProfileReportsUnreadableData(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix permission enforcement")
	}
	for _, target := range []string{"directory", "Local State"} {
		t.Run(target, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			root := filepath.Join(home, "Library", "Application Support", "Google", "Chrome")
			if err := os.MkdirAll(root, 0o700); err != nil {
				t.Fatal(err)
			}
			blocked := root
			if target == "Local State" {
				blocked = filepath.Join(root, target)
				if err := os.WriteFile(blocked, []byte(`{"profile":{}}`), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Chmod(blocked, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { os.Chmod(blocked, 0o700) })
			cmd := NewRootCommand()
			var out bytes.Buffer
			cmd.SetOut(&out)
			_, err := promptChromeProfile(cmd, bufio.NewReader(strings.NewReader("\n")))
			if !errors.Is(err, os.ErrPermission) {
				t.Fatalf("profile discovery error = %v, want permission error", err)
			}
			if !strings.Contains(err.Error(), "Full Disk Access") || strings.Contains(err.Error(), home) {
				t.Fatalf("expected permission guidance without private paths: %v", err)
			}
			if out.Len() != 0 {
				t.Fatalf("unreadable profiles were offered for selection: %s", &out)
			}
		})
	}
}

func TestSetupCookieFailurePreservesConfig(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake shell executable uses /bin/sh")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	writeFakeExecutable(t, filepath.Join(binDir, "yt-dlp"), "#!/bin/sh\necho 'ERROR: could not find chrome cookies database' >&2\nexit 1\n")
	paths := config.PathsForHome(home)
	original := config.Default(paths)
	original.Cookies = config.CookieConfig{Enabled: true, Browser: "firefox", Profile: "existing"}
	if err := config.Save(paths.ConfigFile, original); err != nil {
		t.Fatal(err)
	}
	cmd := NewRootCommand()
	cmd.SetArgs([]string{"setup", "cookies", "--browser", "chrome", "--profile", "Profile 2"})
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	if err := cmd.Execute(); err == nil {
		t.Fatal("unusable cookie configuration accepted")
	}
	got, err := config.Load(paths.ConfigFile, config.Default(paths))
	if err != nil {
		t.Fatal(err)
	}
	if got != original {
		t.Fatalf("failed validation changed config: got %+v, want %+v", got, original)
	}
}
