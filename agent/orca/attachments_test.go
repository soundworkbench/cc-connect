package orca

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

func TestInspectAttachmentVisibility_ScriptDetection(t *testing.T) {
	dir := t.TempDir()
	attDir := filepath.Join(dir, "attachments")

	writeScript := func(name, content string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o755); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return p
	}

	officialNativeLauncher := writeScript("orca", `#!/usr/bin/env sh
set -eu
export ORCA_USER_DATA_PATH='/srv/xiaoman/orca-butler/home/.config/orca'
unset NODE_OPTIONS NODE_REPL_EXTERNAL_MODULE ELECTRON_RUN_AS_NODE
exec '/srv/xiaoman/orca-butler/1.4.280/orca-server-1.4.280-linux-x64/runtimes/node-abc/bin/node' '/srv/xiaoman/orca-butler/1.4.280/orca-server-1.4.280-linux-x64/orcad/out/cli/index.js' "$@"
`)

	genericLocalWrapper := writeScript("orca-local", `#!/bin/sh
# Local helper script (not docker or ssh)
export ORCA_USER_DATA_PATH="/var/lib/orca"
exec /opt/orca/bin/orca "$@" # local binary only, not podman
`)

	dockerWrapper := writeScript("orca-peipei", `#!/bin/sh
exec docker exec -i orca-peipei /usr/local/bin/orca "$@"
`)

	sshWrapper := writeScript("orca-remote", `#!/bin/sh
exec ssh -T bot@remote-host /usr/local/bin/orca "$@"
`)

	fullPathPodmanWrapper := writeScript("orca-pod", `#!/usr/bin/env bash
exec /usr/bin/podman exec -i orca-box orca "$@"
`)

	limaWrapper := writeScript("orca-vm", `#!/bin/sh
exec limactl shell default orca "$@"
`)

	cases := []struct {
		name      string
		orcaBin   string
		wantCode  string
		wantLevel slog.Level
	}{
		{
			name:      "official_native_orca_launcher_no_warn",
			orcaBin:   officialNativeLauncher,
			wantCode:  "ok",
			wantLevel: slog.LevelDebug,
		},
		{
			name:      "generic_local_wrapper_no_warn",
			orcaBin:   genericLocalWrapper,
			wantCode:  "ok",
			wantLevel: slog.LevelDebug,
		},
		{
			name:      "docker_wrapper_warns_when_unconfigured",
			orcaBin:   dockerWrapper,
			wantCode:  "container_unmapped",
			wantLevel: slog.LevelWarn,
		},
		{
			name:      "ssh_wrapper_warns_when_unconfigured",
			orcaBin:   sshWrapper,
			wantCode:  "container_unmapped",
			wantLevel: slog.LevelWarn,
		},
		{
			name:      "full_path_podman_wrapper_warns",
			orcaBin:   fullPathPodmanWrapper,
			wantCode:  "container_unmapped",
			wantLevel: slog.LevelWarn,
		},
		{
			name:      "lima_wrapper_warns",
			orcaBin:   limaWrapper,
			wantCode:  "container_unmapped",
			wantLevel: slog.LevelWarn,
		},
		{
			name:      "binary_name_container_hint_warns",
			orcaBin:   filepath.Join(dir, "orca-container"),
			wantCode:  "container_unmapped",
			wantLevel: slog.LevelWarn,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := inspectAttachmentVisibility(tc.orcaBin, attDir, false, nil)
			if res.Code != tc.wantCode || res.Level != tc.wantLevel {
				t.Fatalf("inspectAttachmentVisibility(%q) = %+v, want code=%q level=%v", tc.orcaBin, res, tc.wantCode, tc.wantLevel)
			}
		})
	}
}
