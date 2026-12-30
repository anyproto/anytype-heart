package builtinobjects

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIsAnyBlockArchive(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		zip   bool
		want  bool
	}{
		{name: "v2 zip", files: map[string]string{"index.json": "{}"}, zip: true, want: true},
		{name: "v2 zip wrapped in a folder", files: map[string]string{"bundle/index.json": "{}"}, zip: true, want: true},
		{name: "v2 folder", files: map[string]string{"index.json": "{}"}, want: true},
		{name: "v1 zip", files: map[string]string{"profile": "", "objects/a.pb": ""}, zip: true, want: false},
		{name: "folder without a bundle", files: map[string]string{"notes.md": ""}, want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// given
			path := writeFiles(t, tc.files, tc.zip)

			// when
			got := isAnyBlockArchive(path)

			// then
			assert.Equal(t, tc.want, got)
		})
	}
}

func writeFiles(t *testing.T, files map[string]string, asZip bool) string {
	dir := t.TempDir()
	if !asZip {
		for name, content := range files {
			path := filepath.Join(dir, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
			require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
		}
		return dir
	}
	path := filepath.Join(dir, "bundle.zip")
	f, err := os.Create(path)
	require.NoError(t, err)
	w := zip.NewWriter(f)
	for name, content := range files {
		entry, err := w.Create(name)
		require.NoError(t, err)
		_, err = entry.Write([]byte(content))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
	require.NoError(t, f.Close())
	return path
}
