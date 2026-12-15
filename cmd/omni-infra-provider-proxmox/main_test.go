// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at http://mozilla.org/MPL/2.0/.

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestResolveServiceAccountKey(t *testing.T) {
	dir := t.TempDir()

	keyFile := filepath.Join(dir, "key")
	require.NoError(t, os.WriteFile(keyFile, []byte("a2V5Cg==\n"), 0o600))

	for _, test := range []struct {
		name     string
		key      string
		keyFile  string
		expected string
		errors   bool
	}{
		{
			name: "neither set",
		},
		{
			name:     "inline key",
			key:      "a2V5Cg==",
			expected: "a2V5Cg==",
		},
		{
			name:     "key file, trailing newline stripped",
			keyFile:  keyFile,
			expected: "a2V5Cg==",
		},
		{
			name:    "both set",
			key:     "a2V5Cg==",
			keyFile: keyFile,
			errors:  true,
		},
		{
			name:    "missing key file",
			keyFile: filepath.Join(dir, "absent"),
			errors:  true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			actual, err := resolveServiceAccountKey(test.key, test.keyFile)
			if test.errors {
				require.Error(t, err)

				return
			}

			require.NoError(t, err)
			require.Equal(t, test.expected, actual)
		})
	}
}
