package common

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/anyproto/anytype-heart/core/block/import/common/source"
	"github.com/anyproto/anytype-heart/pkg/lib/core"
)

// ProvideFileName returns a URL or the path to a staged attachment. An empty
// path means the reference could not be resolved to an importable file.
func ProvideFileName(fileName string, filesSource source.Source, importPath string, tempDirProvider core.TempDirProvider) (string, bool, error) {
	if scheme, rest, ok := strings.Cut(fileName, "://"); ok {
		switch scheme = strings.ToLower(scheme); scheme {
		case "http", "https":
			return scheme + "://" + rest, false, nil
		}
	}
	if fileName == "" {
		return "", false, nil
	}

	switch filesSource.(type) {
	case *source.File:
		return stageLocalAttachment(filepath.Dir(importPath), fileName, tempDirProvider)
	case *source.Directory:
		return stageLocalAttachment(importPath, fileName, tempDirProvider)
	}

	// Archive paths use forward slashes on all platforms. Localize also
	// rejects absolute paths and dot components before looking up the entry.
	name, err := archiveAttachmentName(fileName)
	if err != nil {
		return "", false, nil
	}
	var stagedPath string
	err = filesSource.ProcessFile(fileName, func(fileReader io.ReadCloser) error {
		var err error
		stagedPath, err = stageAttachment(name, fileReader, tempDirProvider)
		return err
	})
	if errors.Is(err, os.ErrNotExist) {
		return "", false, nil
	}
	return stagedPath, stagedPath != "", err
}

func archiveAttachmentName(fileName string) (string, error) {
	localName, err := filepath.Localize(fileName)
	if err != nil || localName == "." || strings.Contains(fileName, `\`) || (len(fileName) >= 2 && fileName[1] == ':') {
		return "", os.ErrInvalid
	}
	return filepath.Base(localName), nil
}

func stageLocalAttachment(importRoot, fileName string, tempDirProvider core.TempDirProvider) (string, bool, error) {
	if filepath.IsAbs(fileName) {
		absoluteRoot, err := filepath.Abs(importRoot)
		if err != nil {
			return "", false, err
		}
		fileName, err = filepath.Rel(absoluteRoot, fileName)
		if err != nil {
			return "", false, nil
		}
	}
	if !filepath.IsLocal(fileName) {
		return "", false, nil
	}
	root, err := os.OpenRoot(importRoot)
	if err != nil {
		return "", false, err
	}
	defer root.Close()

	info, err := root.Stat(fileName)
	if err != nil || !info.Mode().IsRegular() {
		return "", false, nil
	}
	file, err := root.Open(fileName)
	if err != nil {
		return "", false, nil
	}
	defer file.Close()
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", false, nil
	}

	// Upload happens after conversion. Keep the bytes from the root-scoped
	// file handle so the uploader does not reopen a path in the input tree.
	stagedPath, err := stageAttachment(filepath.Base(fileName), file, tempDirProvider)
	return stagedPath, stagedPath != "", err
}

func stageAttachment(name string, reader io.Reader, tempDirProvider core.TempDirProvider) (string, error) {
	// A private directory keeps same-named attachments from replacing each
	// other and preserves the original basename for the uploader.
	stageDir, err := os.MkdirTemp(tempDirProvider.TempDir(), "import-attachment-")
	if err != nil {
		return "", fmt.Errorf("create attachment directory: %w", err)
	}
	stagedPath := filepath.Join(stageDir, name)
	file, err := os.OpenFile(stagedPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		_ = os.Remove(stageDir)
		return "", fmt.Errorf("create staged attachment: %w", err)
	}
	_, copyErr := io.Copy(file, reader)
	if err := errors.Join(copyErr, file.Close()); err != nil {
		_ = os.Remove(stagedPath)
		_ = os.Remove(stageDir)
		return "", fmt.Errorf("stage attachment: %w", err)
	}
	return stagedPath, nil
}
