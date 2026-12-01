package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sluice/internal/platform"
)

// Missing either explicit override must fail before creating default state.
func TestC8TestInstanceRequiresBothExplicitPaths(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	root := t.TempDir()
	t.Setenv("HOME", root)
	home, err := os.UserHomeDir()
	if err != nil || home != root {
		t.Fatal("HOME isolation failed")
	}
	defaults := platform.Paths{ConfigPath: filepath.Join(root, "defaults", "config.toml"), StateDir: filepath.Join(root, "defaults", "state")}
	for _, flags := range [][]string{nil, {"--config", filepath.Join(root, "custom", "config.toml")}, {"--state-dir", filepath.Join(root, "custom", "state")}} {
		var out, stderr bytes.Buffer
		args := append(append([]string{}, flags...), "init")
		code := runWithDeps(context.Background(), args, &out, &stderr, cliDeps{defaultPaths: func() (platform.Paths, error) { return defaults, nil }})
		if code != ExitInput || !strings.Contains(stderr.String(), "ROUTER_TEST_INSTANCE") {
			t.Errorf("missing explicit paths accepted: code=%d stderr=%s", code, stderr.String())
		}
	}
	if _, err := os.Stat(filepath.Dir(defaults.ConfigPath)); !os.IsNotExist(err) {
		t.Fatal("default directory touched")
	}
}

func TestC8TestInstanceRejectsDefaultDirectoryAliases(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	root := t.TempDir()
	t.Setenv("HOME", root)
	defaults := platform.Paths{ConfigPath: filepath.Join(root, "default", "config.toml"), StateDir: filepath.Join(root, "default", "state")}
	if err := os.MkdirAll(filepath.Dir(defaults.ConfigPath), 0700); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(root, "alias")
	if err := os.Symlink(filepath.Dir(defaults.ConfigPath), alias); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(root, "default", "nested", "config.toml"), filepath.Join(alias, "nested", "config.toml")} {
		var out, stderr bytes.Buffer
		code := runWithDeps(context.Background(), []string{"--config", path, "--state-dir", filepath.Join(root, "custom-state"), "init"}, &out, &stderr, cliDeps{defaultPaths: func() (platform.Paths, error) { return defaults, nil }})
		if code != ExitInput {
			t.Errorf("default alias accepted: %d", code)
		}
	}
}

func TestC8DefaultGuardsResolveFilesystemMeaning(t *testing.T) {
	t.Setenv("ROUTER_TEST_INSTANCE", "1")
	root := task6PrivateHome(t)
	defaults, err := platform.DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{filepath.Dir(defaults.ConfigPath), defaults.StateDir} {
		if err := os.MkdirAll(filepath.Join(dir, "inner"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, field := range []string{"config", "state"} {
		base := filepath.Dir(defaults.ConfigPath)
		if field == "state" {
			base = defaults.StateDir
		}
		jump := filepath.Join(root, "jump-"+field)
		if err := os.Symlink(filepath.Join(base, "inner"), jump); err != nil {
			t.Fatal(err)
		}
		dangling := filepath.Join(root, "dangling-"+field)
		if err := os.Symlink(filepath.Join(base, "not-created"), dangling); err != nil {
			t.Fatal(err)
		}
		aliases := map[string]string{
			"symlink-parent": jump + string(filepath.Separator) + "..",
			"case":           filepath.Join(filepath.Dir(base), strings.ToUpper(filepath.Base(base))),
			"dangling":       dangling,
		}
		for name, alias := range aliases {
			if name == "case" {
				a, err := os.Stat(alias)
				b, _ := os.Stat(base)
				if err != nil || !os.SameFile(a, b) {
					continue // No case alias on this filesystem; symlink cases still run.
				}
			}
			for _, command := range []string{"serve", "init", "migrate"} {
				t.Run(field+"/"+name+"/"+command, func(t *testing.T) {
					cfg, state := filepath.Join(root, "custom.toml"), filepath.Join(root, "custom-state")
					if field == "config" {
						cfg = alias + string(filepath.Separator) + "missing/" + command + ".toml"
					} else {
						state = alias + string(filepath.Separator) + "missing/state"
					}
					var out, stderr bytes.Buffer
					code := runWithDeps(context.Background(), []string{"--config", cfg, "--state-dir", state, command}, &out, &stderr, cliDeps{defaultPaths: func() (platform.Paths, error) { return defaults, nil }})
					if code != ExitInput || !strings.Contains(stderr.String(), "ROUTER_TEST_INSTANCE") {
						t.Errorf("default filesystem alias admitted: code=%d stderr=%s", code, stderr.String())
					}
				})
			}
		}
	}
}

func TestC8LifecycleFixtureOwnsUserPaths(t *testing.T) {
	root := t.TempDir()
	prepareTestRouterConfig(t, root)
	paths, err := platform.DefaultPaths()
	if err != nil {
		t.Fatal(err)
	}
	dir, err := platform.UserInstanceDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{paths.ConfigPath, paths.StateDir, dir, os.Getenv("APPDATA"), os.Getenv("LOCALAPPDATA"), os.Getenv("XDG_DATA_HOME")} {
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			t.Errorf("fixture does not own platform path %q", path)
		}
	}
}

func TestC8CommandsUseCheckedPathsForIO(t *testing.T) {
	for _, command := range []string{"init", "migrate", "serve"} {
		t.Run(command, func(t *testing.T) {
			t.Setenv("ROUTER_TEST_INSTANCE", "1")
			path, state := c1Files(t, `{"version":1,"models":[],"providers":[],"links":[],"retired":{"providers":[]}}`)
			if command == "migrate" {
				path, state = c5Files(t)
			}
			target := filepath.Dir(path)
			if err := os.Mkdir(filepath.Join(target, "inner"), 0700); err != nil {
				t.Fatal(err)
			}
			outside := t.TempDir()
			jump := filepath.Join(outside, "jump")
			if err := os.Symlink(filepath.Join(target, "inner"), jump); err != nil {
				t.Fatal(err)
			}
			if command == "init" {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
			}
			if command == "serve" {
				dataAddr, controlAddr := freeLoopbackPair(t)
				writeConfig(t, path, "schema_version=4\n[server]\ndata_addr=\""+dataAddr+"\"\ncontrol_addr=\""+controlAddr+"\"\n")
			}
			var out, stderr bytes.Buffer
			budget := time.Second
			if command == "serve" {
				budget = 10 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), budget)
			defer cancel()
			container, pinErr := os.OpenRoot(target)
			if pinErr != nil {
				t.Fatal("fixture container pin")
			}
			defer container.Close()
			args := []string{"--config", jump + "/../config.toml", "--state-dir", jump + "/../state", command}
			code := ExitInput
			if command == "migrate" {
				code = Run(ctx, args, &out, &stderr)
			} else {
				code = RunWithPrivacyContainer(ctx, args, cancelOnServeReady{&out, cancel}, &stderr, container)
			}
			if code != ExitSuccess {
				t.Fatalf("checked filesystem paths were not used: %d %s", code, stderr.String())
			}
			if command == "serve" {
				if !strings.Contains(out.String(), "sluice serving data=") {
					t.Fatal("serve never reported readiness")
				}
				if _, err := os.Stat(filepath.Join(state, platform.DatabaseName)); err != nil {
					t.Fatal("serve used lexical state instead of checked state", err)
				}
			} else if command == "migrate" {
				if cfg, err := loadRoutingConfig(path); err != nil || cfg.SchemaVersion != 4 {
					t.Fatal("migration did not update checked config", err)
				}
			} else if _, err := os.Stat(path); err != nil {
				t.Fatal("init did not write checked config", err)
			}
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 1 || entries[0].Name() != "jump" {
				t.Fatalf("command reopened lexical decoy paths: %v %v", entries, err)
			}
		})
	}
}
