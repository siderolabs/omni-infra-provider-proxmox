// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/siderolabs/omni-infra-provider-proxmox/internal/pkg/config"
)

func clearEnv(t *testing.T) {
	t.Helper()

	for _, env := range []string{
		config.URLEnv, config.UsernameEnv, config.PasswordEnv, config.RealmEnv,
		config.TokenIDEnv, config.TokenSecretEnv, config.InsecureSkipVerifyEnv,
	} {
		t.Setenv(env, "")
	}
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

func TestLoadEnvOnly(t *testing.T) {
	clearEnv(t)
	t.Setenv(config.URLEnv, "https://pve:8006/api2/json")
	t.Setenv(config.TokenIDEnv, "omni@pve!provider")
	t.Setenv(config.TokenSecretEnv, "secret")
	t.Setenv(config.InsecureSkipVerifyEnv, "true")

	cfg, err := config.Load("")
	require.NoError(t, err)

	assert.Equal(t, config.Proxmox{
		URL:                "https://pve:8006/api2/json",
		TokenID:            "omni@pve!provider",
		TokenSecret:        "secret",
		InsecureSkipVerify: true,
	}, cfg.Proxmox)
}

func TestLoadFileWithSecretFromEnv(t *testing.T) {
	clearEnv(t)
	t.Setenv(config.UsernameEnv, "ignored")
	t.Setenv(config.PasswordEnv, "from-env")

	path := writeConfig(t, `proxmox:
  url: https://pve:8006/api2/json
  username: omni
  realm: pve
`)

	cfg, err := config.Load(path)
	require.NoError(t, err)

	assert.Equal(t, "omni", cfg.Proxmox.Username, "the file wins over the environment")
	assert.Equal(t, "from-env", cfg.Proxmox.Password, "the environment fills what the file leaves empty")
	assert.Equal(t, "pve", cfg.Proxmox.Realm)
}

func TestLoadErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		err  string
	}{
		{
			name: "no url",
			env:  map[string]string{config.UsernameEnv: "root", config.PasswordEnv: "pw"},
			err:  "proxmox url is required",
		},
		{
			name: "incomplete credentials",
			env:  map[string]string{config.URLEnv: "https://pve", config.UsernameEnv: "root", config.TokenIDEnv: "root@pam!t"},
			err:  "proxmox credentials are required",
		},
		{
			name: "invalid bool",
			env: map[string]string{
				config.URLEnv: "https://pve", config.UsernameEnv: "root", config.PasswordEnv: "pw",
				config.InsecureSkipVerifyEnv: "maybe",
			},
			err: "invalid PROXMOX_INSECURE_SKIP_VERIFY",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearEnv(t)

			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			_, err := config.Load("")
			require.ErrorContains(t, err, tc.err)
		})
	}
}

func TestLoadMissingFile(t *testing.T) {
	clearEnv(t)

	_, err := config.Load(filepath.Join(t.TempDir(), "missing.yaml"))
	require.ErrorContains(t, err, "failed to read Proxmox config file")
}
