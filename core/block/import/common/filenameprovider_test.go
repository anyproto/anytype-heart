package common

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/import/common/source"
)

type attachmentTempDir string

func (d attachmentTempDir) TempDir() string { return string(d) }

func TestProvideFileNameLocal(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "selected")
	staging := attachmentTempDir(t.TempDir())
	require.NoError(t, os.Mkdir(root, 0700))
	document := filepath.Join(root, "document.html")
	inside := filepath.Join(root, "attachment.txt")
	outside := filepath.Join(parent, "outside.txt")
	require.NoError(t, os.WriteFile(document, []byte("document"), 0600))
	require.NoError(t, os.WriteFile(inside, []byte("inside"), 0600))
	require.NoError(t, os.WriteFile(outside, []byte("outside"), 0600))

	for _, tc := range []struct {
		name       string
		importPath string
		ref        string
		want       string
	}{
		{name: "sibling of selected file", importPath: document, ref: "attachment.txt", want: "inside"},
		{name: "absolute path inside selected root", importPath: root, ref: inside, want: "inside"},
		{name: "relative path inside selected root", importPath: root, ref: "attachment.txt", want: "inside"},
		{name: "outside selected root", importPath: document, ref: outside},
		{name: "outside by parent component", importPath: root, ref: filepath.Join("..", "outside.txt")},
		{name: "directory reference", importPath: root, ref: "."},
		{name: "missing file", importPath: root, ref: "missing.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provided, attachment, err := ProvideFileName(tc.ref, source.GetSource(tc.importPath), tc.importPath, staging)
			require.NoError(t, err)
			if tc.want == "" {
				require.False(t, attachment)
				require.Empty(t, provided)
				return
			}
			require.True(t, attachment)
			assertStagedAttachment(t, staging, provided, "attachment.txt", tc.want)
		})
	}

	t.Run("symlinks stay inside the selected root", func(t *testing.T) {
		if err := os.Symlink("attachment.txt", filepath.Join(root, "inside-link.txt")); err != nil {
			t.Skipf("create symlink: %v", err)
		}
		require.NoError(t, os.Symlink(filepath.Join("..", "outside.txt"), filepath.Join(root, "outside-link.txt")))
		provided, attachment, err := ProvideFileName("inside-link.txt", source.NewDirectory(), root, staging)
		require.NoError(t, err)
		require.True(t, attachment)
		assertStagedAttachment(t, staging, provided, "inside-link.txt", "inside")
		provided, attachment, err = ProvideFileName("outside-link.txt", source.NewDirectory(), root, staging)
		require.NoError(t, err)
		require.False(t, attachment)
		require.Empty(t, provided)
	})
}

func TestProvideFileNameArchive(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "documents.zip")
	file, err := os.Create(archivePath)
	require.NoError(t, err)
	writer := zip.NewWriter(file)
	for _, folder := range []string{"first", "second"} {
		entry, err := writer.Create(folder + "/attachment.txt")
		require.NoError(t, err)
		_, err = entry.Write([]byte(folder))
		require.NoError(t, err)
	}
	require.NoError(t, writer.Close())
	require.NoError(t, file.Close())

	archive := source.NewZip()
	require.NoError(t, archive.Initialize(archivePath))
	t.Cleanup(archive.Close)
	staging := attachmentTempDir(t.TempDir())
	first, attachment, err := ProvideFileName("first/attachment.txt", archive, archivePath, staging)
	require.NoError(t, err)
	require.True(t, attachment)
	second, attachment, err := ProvideFileName("second/attachment.txt", archive, archivePath, staging)
	require.NoError(t, err)
	require.True(t, attachment)
	require.NotEqual(t, first, second)
	assertStagedAttachment(t, staging, first, "attachment.txt", "first")
	assertStagedAttachment(t, staging, second, "attachment.txt", "second")

	require.NoError(t, os.WriteFile(filepath.Join(filepath.Dir(archivePath), "external.txt"), []byte("outside archive"), 0600))
	provided, attachment, err := ProvideFileName("external.txt", archive, archivePath, staging)
	require.NoError(t, err)
	require.False(t, attachment)
	require.Empty(t, provided)

	provided, attachment, err = ProvideFileName("https://example.com/attachment.txt", archive, archivePath, staging)
	require.NoError(t, err)
	require.False(t, attachment)
	require.Equal(t, "https://example.com/attachment.txt", provided)
}

func TestArchiveAttachmentName(t *testing.T) {
	for _, name := range []string{"", ".", "../outside.txt", "folder/../file.txt", "/absolute.txt", `C:/absolute.txt`, `folder\file.txt`, "folder/"} {
		_, err := archiveAttachmentName(name)
		require.ErrorIs(t, err, os.ErrInvalid, name)
	}
	name, err := archiveAttachmentName("folder/attachment.txt")
	require.NoError(t, err)
	require.Equal(t, "attachment.txt", name)
}

func assertStagedAttachment(t *testing.T, staging attachmentTempDir, path, baseName, want string) {
	t.Helper()
	require.Equal(t, baseName, filepath.Base(path))
	require.Equal(t, staging.TempDir(), filepath.Dir(filepath.Dir(path)))
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, want, string(contents))
}
