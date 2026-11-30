// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

// Package config describes the connection settings for Proxmox infra provider.
package config

import (
	"cmp"
	"errors"
	"fmt"
	"os"
	"strconv"

	"go.yaml.in/yaml/v4"
)

// Environment variables that fill in the connection settings the config file leaves empty.
const (
	URLEnv                = "PROXMOX_URL"
	UsernameEnv           = "PROXMOX_USERNAME"
	PasswordEnv           = "PROXMOX_PASSWORD"
	RealmEnv              = "PROXMOX_REALM"
	TokenIDEnv            = "PROXMOX_TOKEN_ID"
	TokenSecretEnv        = "PROXMOX_TOKEN_SECRET"
	InsecureSkipVerifyEnv = "PROXMOX_INSECURE_SKIP_VERIFY"
)

// Config describes Proxmox provider configuration.
type Config struct {
	Proxmox Proxmox `yaml:"proxmox"`
}

// Proxmox is the config for accessing Proxmox API.
type Proxmox struct {
	URL string `yaml:"url"`

	Username string `yaml:"username,omitempty"`
	Password string `yaml:"password,omitempty"`
	Realm    string `yaml:"realm,omitempty"`

	TokenID     string `yaml:"tokenID,omitempty"`
	TokenSecret string `yaml:"tokenSecret,omitempty"`

	InsecureSkipVerify bool `yaml:"insecureSkipVerify,omitempty"`
}

// Load reads the config file at path, if path is set, then fills each setting it leaves empty from
// the PROXMOX_* environment variables, and validates the result.
//
// A value in the config file wins over the environment, the same way a flag wins over its environment
// variable. This lets the file hold the non-secret settings while the password or token secret comes
// from the environment, or lets the environment carry everything without a file.
func Load(path string) (Config, error) {
	var cfg Config

	if path != "" {
		f, err := os.Open(path)
		if err != nil {
			return Config{}, fmt.Errorf("failed to read Proxmox config file %q: %w", path, err)
		}

		defer f.Close() //nolint:errcheck

		if err = yaml.NewDecoder(f).Decode(&cfg); err != nil {
			return Config{}, fmt.Errorf("failed to read Proxmox config file %q: %w", path, err)
		}
	}

	if err := cfg.applyEnv(os.Getenv); err != nil {
		return Config{}, err
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}

	return cfg, nil
}

func (c *Config) applyEnv(getenv func(string) string) error {
	p := &c.Proxmox

	p.URL = cmp.Or(p.URL, getenv(URLEnv))
	p.Username = cmp.Or(p.Username, getenv(UsernameEnv))
	p.Password = cmp.Or(p.Password, getenv(PasswordEnv))
	p.Realm = cmp.Or(p.Realm, getenv(RealmEnv))
	p.TokenID = cmp.Or(p.TokenID, getenv(TokenIDEnv))
	p.TokenSecret = cmp.Or(p.TokenSecret, getenv(TokenSecretEnv))

	// The file cannot tell an explicit false from an unset value, so the environment can only enable it.
	if v := getenv(InsecureSkipVerifyEnv); v != "" && !p.InsecureSkipVerify {
		insecure, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid %s value %q: %w", InsecureSkipVerifyEnv, v, err)
		}

		p.InsecureSkipVerify = insecure
	}

	return nil
}

// Validate checks that the config has a URL and one complete set of credentials.
func (c *Config) Validate() error {
	if c.Proxmox.URL == "" {
		return fmt.Errorf("proxmox url is required: set proxmox.url in the config file or %s", URLEnv)
	}

	hasPassword := c.Proxmox.Username != "" && c.Proxmox.Password != ""
	hasToken := c.Proxmox.TokenID != "" && c.Proxmox.TokenSecret != ""

	if !hasPassword && !hasToken {
		return errors.New("proxmox credentials are required: set username and password, or tokenID and tokenSecret, " +
			"in the config file or through the PROXMOX_* environment variables")
	}

	return nil
}
