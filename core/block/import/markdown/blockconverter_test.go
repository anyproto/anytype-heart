package markdown

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/anyproto/anytype-heart/core/block/import/common"
	"github.com/anyproto/anytype-heart/core/block/import/common/source"
	"github.com/anyproto/anytype-heart/core/block/import/markdown/anymark"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

type MockTempDir struct{}

func (m MockTempDir) TempDir() string {
	return os.TempDir()
}

func Test_processFiles(t *testing.T) {
	t.Run("imported directory include mov and pdf files - md file has file blocks", func(t *testing.T) {
		// given
		converter := newMDConverter(&MockTempDir{})
		pdfFile := filepath.Join("testdata", "test.pdf")
		_, err := os.Create(pdfFile)
		assert.Nil(t, err)
		defer os.Remove(pdfFile)

		movFile := filepath.Join("testdata", "test.mov")
		_, err = os.Create(movFile)
		assert.Nil(t, err)
		defer os.Remove(movFile)

		workingDir, err := os.Getwd()
		absolutePath := filepath.Join(workingDir, "testdata")
		source := source.GetSource(absolutePath)

		// Initialize the source with the path
		err = source.Initialize(absolutePath)
		assert.Nil(t, err)

		// when
		files := converter.processFiles(absolutePath, common.NewError(pb.RpcObjectImportRequest_IGNORE_ERRORS), source)

		// then
		assert.Len(t, files.byPath, 22)

		pdfFilePath := filepath.Join(absolutePath, "test.pdf")
		assert.Contains(t, files.byPath, pdfFilePath)

		movFilePath := filepath.Join(absolutePath, "test.mov")
		assert.Contains(t, files.byPath, movFilePath)

		mdFilePath := filepath.Join(absolutePath, "test.md")
		assert.Contains(t, files.byPath, mdFilePath)

		fileBlocks := lo.Filter(files.byPath[mdFilePath].ParsedBlocks, func(item *model.Block, index int) bool {
			return item.GetFile() != nil
		})

		assert.Len(t, fileBlocks, 2)
		assert.Equal(t, pdfFilePath, fileBlocks[0].GetFile().Name)
		assert.Equal(t, movFilePath, fileBlocks[1].GetFile().Name)
	})

	t.Run("imported directory include without mov and pdf files - no file blocks", func(t *testing.T) {
		// given
		converter := newMDConverter(&MockTempDir{})
		workingDir, err := os.Getwd()
		assert.Nil(t, err)
		absolutePath := filepath.Join(workingDir, "testdata")
		source := source.GetSource(absolutePath)

		// Initialize the source with the path
		err = source.Initialize(absolutePath)
		assert.Nil(t, err)

		// when
		files := converter.processFiles(absolutePath, common.NewError(pb.RpcObjectImportRequest_IGNORE_ERRORS), source)

		// then
		assert.Len(t, files.byPath, 20)

		pdfFilePath := filepath.Join(absolutePath, "test.pdf")
		assert.NotContains(t, files.byPath, pdfFilePath)

		movFilePath := filepath.Join(absolutePath, "test.mov")
		assert.NotContains(t, files.byPath, movFilePath)

		mdFilePath := filepath.Join(absolutePath, "test.md")
		assert.Contains(t, files.byPath, mdFilePath)

		fileBlocks := lo.Filter(files.byPath[mdFilePath].ParsedBlocks, func(item *model.Block, index int) bool {
			return item.GetFile() != nil
		})

		assert.Len(t, fileBlocks, 0)
	})
}

func TestHandleSingleMark_CSVLink(t *testing.T) {
	dataCSV := filepath.Join("import", "data", "inventory.csv")
	dataRow := filepath.Join("import", "data", "inventory", "apple.md")
	archiveCSV := filepath.Join("import", "archive", "inventory.csv")
	archiveRow := filepath.Join("import", "archive", "inventory", "pear.md")
	// stray is in the folder named after the link by file name, which is not
	// the folder of any CSV's rows.
	stray := filepath.Join("import", "inventory", "plum.md")
	index := filepath.Join("import", "index.md")
	for _, tc := range []struct {
		name             string
		link             string
		wantTarget       string
		wantInboundLinks map[string]bool
	}{
		{
			name:       "link by path wins over the file the name leads to",
			link:       dataCSV,
			wantTarget: dataCSV,
			wantInboundLinks: map[string]bool{index: false, stray: false,
				dataCSV: true, dataRow: true, archiveCSV: false, archiveRow: false},
		},
		{
			name:       "link by file name",
			link:       filepath.Join("import", "inventory.csv"),
			wantTarget: archiveCSV,
			wantInboundLinks: map[string]bool{index: false, stray: false,
				dataCSV: false, dataRow: false, archiveCSV: true, archiveRow: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			converter := newMDConverter(&MockTempDir{})
			files := &fileContainer{byPath: map[string]*FileInfo{}, byName: map[string]string{}}
			for _, path := range []string{index, dataCSV, dataRow, archiveCSV, archiveRow, stray} {
				files.setFile(path, &FileInfo{OriginalPath: path})
			}
			// The name of both CSV files leads to the archived one.
			files.byName["inventory.csv"] = archiveCSV
			block := &model.Block{Content: &model.BlockContentOfText{Text: &model.BlockContentText{
				Text: "inventory",
				Marks: &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{
					{Range: &model.Range{From: 0, To: 9}, Type: model.BlockContentTextMark_Link, Param: tc.link},
				}},
			}}}
			wantContent := &model.BlockContentOfLink{Link: &model.BlockContentLink{
				TargetBlockId: tc.wantTarget,
				Style:         model.BlockContentLink_Page,
			}}

			// when
			converter.handleSingleMark(block, files, &testMockSource{}, true)

			// then
			gotInboundLinks := make(map[string]bool)
			for path, file := range files.byPath {
				gotInboundLinks[path] = file.HasInboundLinks
			}
			assert.Equal(t, wantContent, block.Content)
			assert.Equal(t, tc.wantInboundLinks, gotInboundLinks)
		})
	}
}

func TestProcessBlocks_UpperCaseCSVLinksToItsRows(t *testing.T) {
	// Inventory.CSV does not become a collection, so it must link to the page
	// of its row itself, whether it is processed before or after the note
	// that links to it.
	indexPath := filepath.Join("import", "index.md")
	csvPath := filepath.Join("import", "data", "Inventory.CSV")
	rowPath := filepath.Join("import", "data", "Inventory", "apple.md")
	for _, tc := range []struct {
		name  string
		order []string
	}{
		{name: "note first", order: []string{indexPath, csvPath, rowPath}},
		{name: "CSV first", order: []string{csvPath, indexPath, rowPath}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			converter := newMDConverter(&MockTempDir{})
			files := &fileContainer{byPath: map[string]*FileInfo{}, byName: map[string]string{}}
			for _, path := range []string{indexPath, csvPath, rowPath} {
				files.setFile(path, &FileInfo{OriginalPath: path})
			}
			files.byPath[indexPath].ParsedBlocks = []*model.Block{{Content: &model.BlockContentOfText{Text: &model.BlockContentText{
				Text: "inventory",
				Marks: &model.BlockContentTextMarks{Marks: []*model.BlockContentTextMark{
					{Range: &model.Range{From: 0, To: 9}, Type: model.BlockContentTextMark_Link, Param: csvPath},
				}},
			}}}}
			want := []string{rowPath}

			// when
			for _, path := range tc.order {
				converter.processBlocks(path, files.byPath[path], files, &testMockSource{})
			}

			// then
			var got []string
			for _, b := range files.byPath[csvPath].ParsedBlocks {
				if link := b.GetLink(); link != nil {
					got = append(got, link.TargetBlockId)
				}
			}
			assert.Equal(t, want, got)
		})
	}
}

func TestIsWebURL(t *testing.T) {
	for _, tc := range []struct {
		path string
		want bool
	}{
		{path: "https://example.org/notes.md", want: true},
		{path: "http://example.org/notes.md", want: true},
		{path: "HTTPS://example.org/notes.md", want: true},
		{path: "Http://example.org/notes.md", want: true},
		{path: "HtTp:server/notes.md", want: true},
		{path: "https:notes.md", want: true},
		{path: "httpx:notes.md", want: false},
		{path: "http-notes.md", want: false},
		{path: `C:\Users\me\notes.md`, want: false},
		{path: "C:/Users/me/notes.md", want: false},
		{path: "ftp://example.org/notes.md", want: false},
		{path: "https.md", want: false},
		{path: "import/https:/example.org/notes.md", want: false},
		{path: "", want: false},
	} {
		t.Run(tc.path, func(t *testing.T) {
			// when
			got := isWebURL(tc.path)

			// then
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestNormalizePath_KeepsWebURL(t *testing.T) {
	for _, path := range []string{"https://example.org//a/../notes.md", "HTTPS://example.org//a/../notes.md", "HtTp:server//a/../notes.md"} {
		t.Run(path, func(t *testing.T) {
			// given
			want := path

			// when
			got := normalizePath(path)

			// then
			assert.Equal(t, want, got)
		})
	}
}

func TestProcessTextBlock_LinkFoundByFileName(t *testing.T) {
	csvPath := filepath.Join("import", "data", "inventory.csv")
	pdfPath := filepath.Join("import", "docs", "spec.pdf")
	mdPath := filepath.Join("import", "docs", "notes.md")
	indexPath := filepath.Join("import", "index.md")
	link := func(from, to int32, param string) *model.BlockContentTextMark {
		return &model.BlockContentTextMark{Range: &model.Range{From: from, To: to}, Type: model.BlockContentTextMark_Link, Param: param}
	}
	mention := func(from, to int32, param string) *model.BlockContentTextMark {
		return &model.BlockContentTextMark{Range: &model.Range{From: from, To: to}, Type: model.BlockContentTextMark_Mention, Param: param}
	}
	italic := func(from, to int32) *model.BlockContentTextMark {
		return &model.BlockContentTextMark{Range: &model.Range{From: from, To: to}, Type: model.BlockContentTextMark_Italic}
	}
	text := func(text string, marks ...*model.BlockContentTextMark) *model.BlockContentOfText {
		return &model.BlockContentOfText{Text: &model.BlockContentText{Text: text, Marks: &model.BlockContentTextMarks{Marks: marks}}}
	}
	// Each link names its target by file name only, next to index.md, so the
	// target is found by name. The block must point at the target's path.
	for _, tc := range []struct {
		name    string
		content *model.BlockContentOfText
		want    model.IsBlockContent
	}{
		{
			name:    "CSV link next to another link becomes a mention of the CSV's path",
			content: text("See inventory and docs", link(4, 13, filepath.Join("import", "inventory.csv")), link(18, 22, "https://x.io")),
			want:    text("See inventory and docs", mention(4, 13, csvPath), link(18, 22, "https://x.io")),
		},
		{
			name:    "whole-line md link becomes a link block to the md's path",
			content: text("notes", link(0, 5, filepath.Join("import", "notes.md"))),
			want: &model.BlockContentOfLink{Link: &model.BlockContentLink{
				TargetBlockId: mdPath,
				Style:         model.BlockContentLink_Page,
			}},
		},
		{
			name:    "md link inside text becomes a mention of the md's path",
			content: text("See notes", link(4, 9, filepath.Join("import", "notes.md"))),
			want:    text("See notes", mention(4, 9, mdPath)),
		},
		{
			name:    "whole-line link to a file becomes a file block with the file's path",
			content: text("spec", link(0, 4, filepath.Join("import", "spec.pdf"))),
			want:    anymark.ConvertTextToFile(pdfPath),
		},
		{
			name:    "whole-line link to a file with formatting becomes a file block with the file's path",
			content: text("review spec", italic(7, 11), link(0, 11, filepath.Join("import", "spec.pdf"))),
			want:    anymark.ConvertTextToFile(pdfPath),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			converter := newMDConverter(&MockTempDir{})
			files := &fileContainer{byPath: map[string]*FileInfo{}, byName: map[string]string{}}
			for _, path := range []string{indexPath, csvPath, pdfPath, mdPath} {
				files.setFile(path, &FileInfo{OriginalPath: path})
			}
			block := &model.Block{Content: tc.content}

			// when
			converter.processTextBlock(block, files, &testMockSource{}, true)

			// then
			assert.Equal(t, tc.want, block.Content)
		})
	}
}

func TestCreateDirectoryPages_EmptyRootName(t *testing.T) {
	// Test that empty root directory names fallback to rootCollectionName
	converter := newMDConverter(&MockTempDir{})

	// Create test files
	files := &fileContainer{
		byPath: map[string]*FileInfo{
			"doc1.md":        {OriginalPath: "doc1.md", Title: "Document 1"},
			"subdir/doc2.md": {OriginalPath: "subdir/doc2.md", Title: "Document 2"},
		},
		byName: map[string]string{},
	}
	for path := range files.byPath {
		files.byName[filepath.Base(path)] = path
	}

	// Test with empty root path (simulating zip import)
	converter.createDirectoryPages("", files)

	// Check that root directory page was created with fallback name
	rootPage, exists := files.byPath[""]
	assert.True(t, exists, "Root directory page should exist")
	assert.Equal(t, rootCollectionName, rootPage.Title, "Empty root should use rootCollectionName")
	assert.True(t, rootPage.IsRootDirPage, "Root directory page should have IsRootDirPage set")

	// Test with "." as root path
	files2 := &fileContainer{
		byPath: map[string]*FileInfo{
			"doc1.md": {OriginalPath: "doc1.md", Title: "Document 1"},
		},
		byName: map[string]string{},
	}
	for path := range files2.byPath {
		files2.byName[filepath.Base(path)] = path
	}

	converter.createDirectoryPages(".", files2)

	rootPage2, exists := files2.byPath[""]
	require.True(t, exists, "Root directory page should exist for '.'")
	assert.Equal(t, rootCollectionName, rootPage2.Title, "Root '.' should use rootCollectionName")
}

func TestCreateDirectoryPages_SkipHiddenDirectories(t *testing.T) {
	// Test that directories starting with "." are skipped
	converter := newMDConverter(&MockTempDir{})

	// Create test files including hidden directories
	files := &fileContainer{
		byPath: map[string]*FileInfo{
			"doc1.md":                     {OriginalPath: "doc1.md", Title: "Document 1"},
			".hidden/doc2.md":             {OriginalPath: ".hidden/doc2.md", Title: "Document 2"},
			".git/config":                 {OriginalPath: ".git/config", Title: "Git Config"},
			"visible/doc3.md":             {OriginalPath: "visible/doc3.md", Title: "Document 3"},
			"visible/.obsidian/workspace": {OriginalPath: "visible/.obsidian/workspace", Title: "Obsidian Workspace"},
		},
		byName: map[string]string{},
	}
	for path := range files.byPath {
		files.byName[filepath.Base(path)] = path
	}

	// Create directory pages
	converter.createDirectoryPages("", files)

	// Check that hidden directories were not created
	_, hiddenExists := files.byPath[".hidden"]
	assert.False(t, hiddenExists, "Hidden directory .hidden should not have a page")

	_, gitExists := files.byPath[".git"]
	assert.False(t, gitExists, "Hidden directory .git should not have a page")

	_, obsidianExists := files.byPath["visible/.obsidian"]
	assert.False(t, obsidianExists, "Hidden subdirectory .obsidian should not have a page")

	// Check that visible directory was created
	visiblePage, visibleExists := files.byPath["visible"]
	assert.True(t, visibleExists, "Visible directory should have a page")

	// Check that visible directory doesn't contain links to hidden subdirectories
	if visibleExists {
		hasHiddenLink := false
		for _, block := range visiblePage.ParsedBlocks {
			if link := block.GetLink(); link != nil {
				if link.TargetBlockId == "visible/.obsidian" {
					hasHiddenLink = true
					break
				}
			}
		}
		assert.False(t, hasHiddenLink, "Visible directory should not contain links to hidden subdirectories")
	}

	// Check that root directory page exists but doesn't contain hidden directories
	rootPage, rootExists := files.byPath[""]
	assert.True(t, rootExists, "Root directory page should exist")

	if rootExists {
		hiddenLinkCount := 0
		for _, block := range rootPage.ParsedBlocks {
			if link := block.GetLink(); link != nil {
				if strings.HasPrefix(filepath.Base(link.TargetBlockId), ".") {
					hiddenLinkCount++
				}
			}
		}
		assert.Equal(t, 0, hiddenLinkCount, "Root directory should not contain links to hidden directories")
	}
}

func TestCreateDirectoryPages_PathImport(t *testing.T) {
	// Test Example 1: Regular path import
	converter := newMDConverter(&MockTempDir{})

	// Create test files matching Example 1
	files := &fileContainer{
		byPath: map[string]*FileInfo{
			"/home/links/.obsidian/app.json": {
				OriginalPath: "/home/links/.obsidian/app.json",
				Title:        "app",
			},
			"/home/links/.obsidian/workspace.json": {
				OriginalPath: "/home/links/.obsidian/workspace.json",
				Title:        "workspace",
			},
			"/home/links/01. Test.md": {
				OriginalPath: "/home/links/01. Test.md",
				Title:        "01. Test",
			},
			"/home/links/Z.md": {
				OriginalPath: "/home/links/Z.md",
				Title:        "Index",
			},
			"/home/links/X.md": {
				OriginalPath: "/home/links/X.md",
				Title:        "Рецепты",
			},
			"/home/links/Y.md": {
				OriginalPath: "/home/links/Y.md",
				Title:        "Стейки",
			},
		},
		byName: map[string]string{},
	}
	for path := range files.byPath {
		files.byName[filepath.Base(path)] = path
	}

	// Create directory pages
	converter.createDirectoryPages("/home/links", files)

	// Check that root directory page was created
	rootPage, exists := files.byPath["/home/links"]
	assert.True(t, exists, "Root directory page should exist")
	assert.Equal(t, "links", rootPage.Title)
	assert.True(t, rootPage.IsRootDirPage)

	// Check that .obsidian directory was NOT created
	_, obsidianExists := files.byPath["/home/links/.obsidian"]
	assert.False(t, obsidianExists, "Hidden .obsidian directory should not have a page")

	// Check root page has links to markdown files but not to hidden directories
	assert.True(t, len(rootPage.ParsedBlocks) > 0, "Root should have links")

	// Count links to markdown files
	mdLinkCount := 0
	for _, block := range rootPage.ParsedBlocks {
		if link := block.GetLink(); link != nil {
			target := link.TargetBlockId
			if strings.HasSuffix(target, ".md") {
				mdLinkCount++
			}
			// Ensure no links to hidden directories
			assert.False(t, strings.Contains(target, ".obsidian"), "Should not link to hidden directories")
		}
	}
	assert.Equal(t, 4, mdLinkCount, "Should have 4 markdown file links")
}

func TestCreateDirectoryPages_ZipImport(t *testing.T) {
	// Test Example 2: Zip import with single root directory
	converter := newMDConverter(&MockTempDir{})

	// Create test files matching Example 2
	files := &fileContainer{
		byPath: map[string]*FileInfo{
			"links/Index.md": {
				OriginalPath: "links/Index.md",
				Title:        "Index",
			},
			"links/.obsidian/graph.json": {
				OriginalPath: "links/.obsidian/graph.json",
				Title:        "graph",
			},
			"links/.obsidian/workspace.json": {
				OriginalPath: "links/.obsidian/workspace.json",
				Title:        "workspace",
			},
			"links/01. Test.md": {
				OriginalPath: "links/01. Test.md",
				Title:        "01. Test",
			},
			"links/Стейки.md": {
				OriginalPath: "links/Стейки.md",
				Title:        "Стейки",
			},
			"links/Рецепты.md": {
				OriginalPath: "links/Рецепты.md",
				Title:        "Рецепты",
			},
		},
		byName: map[string]string{},
	}
	for path := range files.byPath {
		files.byName[filepath.Base(path)] = path
	}

	// Create directory pages
	converter.createDirectoryPages("/home/links.zip", files)

	// Check that the single "links" directory was treated as root
	// The root page should be created at "" (empty path)
	rootPage, exists := files.byPath[""]
	assert.True(t, exists, "Root directory page should exist at empty path")
	assert.Equal(t, rootCollectionName, rootPage.Title, "Root should use rootCollectionName")
	assert.True(t, rootPage.IsRootDirPage)

	// Check that .obsidian directory was NOT created
	_, obsidianExists := files.byPath["links/.obsidian"]
	assert.False(t, obsidianExists, "Hidden .obsidian directory should not have a page")

	// The original "links" directory should not exist as a separate page
	_, linksExists := files.byPath["links"]
	assert.False(t, linksExists, "Single root 'links' directory should be omitted")

	// Check root page has links to markdown files
	assert.True(t, len(rootPage.ParsedBlocks) > 0, "Root should have links")

	// Count links to markdown files
	mdLinkCount := 0
	for _, block := range rootPage.ParsedBlocks {
		if link := block.GetLink(); link != nil {
			target := link.TargetBlockId
			if strings.HasSuffix(target, ".md") {
				mdLinkCount++
			}
			// Ensure no links to hidden directories
			assert.False(t, strings.Contains(target, ".obsidian"), "Should not link to hidden directories")
		}
	}
	assert.Equal(t, 4, mdLinkCount, "Should have 4 markdown file links")
}

func TestCreateDirectoryPages_NestedDirectories(t *testing.T) {
	// Test with nested directory structure
	converter := newMDConverter(&MockTempDir{})

	// Create test files with nested structure
	files := &fileContainer{
		byPath: map[string]*FileInfo{
			"root/index.md": {
				OriginalPath: "root/index.md",
				Title:        "Index",
			},
			"root/docs/guide.md": {
				OriginalPath: "root/docs/guide.md",
				Title:        "Guide",
			},
			"root/docs/api/reference.md": {
				OriginalPath: "root/docs/api/reference.md",
				Title:        "API Reference",
			},
			"root/.config/settings.json": {
				OriginalPath: "root/.config/settings.json",
				Title:        "Settings",
			},
		},
		byName: map[string]string{},
	}
	for path := range files.byPath {
		files.byName[filepath.Base(path)] = path
	}

	// Create directory pages
	converter.createDirectoryPages("", files)

	// Check that root was properly handled
	rootPage, exists := files.byPath[""]
	assert.True(t, exists, "Root directory page should exist")
	assert.Equal(t, rootCollectionName, rootPage.Title)
	assert.True(t, rootPage.IsRootDirPage)

	// Check that nested directories were created
	_, docsExists := files.byPath["docs"]
	assert.True(t, docsExists, "docs directory page should exist")

	_, apiExists := files.byPath["docs/api"]
	assert.True(t, apiExists, "docs/api directory page should exist")

	// Check that hidden directory was not created
	_, configExists := files.byPath[".config"]
	assert.False(t, configExists, ".config hidden directory should not have a page")
}

func TestFindCommonPrefix(t *testing.T) {
	tests := []struct {
		name     string
		path1    string
		path2    string
		expected string
	}{
		{
			name:     "same directory",
			path1:    "/home/links",
			path2:    "/home/links",
			expected: "/home/links",
		},
		{
			name:     "parent and child",
			path1:    "/home",
			path2:    "/home/links",
			expected: "/home",
		},
		{
			name:     "siblings",
			path1:    "/home/links",
			path2:    "/home/docs",
			expected: "/home",
		},
		{
			name:     "no common prefix",
			path1:    "/Users/roman",
			path2:    "/home/user",
			expected: "",
		},
		{
			name:     "relative paths",
			path1:    "links/docs",
			path2:    "links/api",
			expected: "links",
		},
		{
			name:     "empty paths",
			path1:    "",
			path2:    "",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := findCommonPrefix(tt.path1, tt.path2)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestMdConverter_isWholeLineLink(t *testing.T) {
	for _, tc := range []struct {
		name     string
		text     string
		from, to int32
		want     bool
	}{
		{name: "link is the whole text", text: "link", from: 0, to: 4, want: true},
		{name: "only whitespace around the link", text: " link ", from: 1, to: 5, want: true},
		{name: "text after the link", text: "linky", from: 0, to: 4, want: false},
		{name: "text before the link", text: "a link", from: 2, to: 6, want: false},
		{name: "emoji counts two units", text: "\U0001F600 x", from: 0, to: 4, want: true},
		{name: "emoji counts two units, text after", text: "\U0001F600 xy", from: 0, to: 4, want: false},
		{name: "negative start is clamped", text: "done", from: -1, to: 4, want: true},
		{name: "negative end", text: "done", from: 0, to: -1, want: false},
		{name: "reversed range", text: "done", from: 3, to: 1, want: false},
		{name: "empty range", text: "done", from: 2, to: 2, want: false},
		{name: "end past the text is clamped", text: "done", from: 0, to: 10, want: true},
		{name: "start past the text", text: "done", from: 5, to: 10, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// given
			m := newMDConverter(&MockTempDir{})
			mark := &model.BlockContentTextMark{Range: &model.Range{From: tc.from, To: tc.to}, Type: model.BlockContentTextMark_Link}

			// when
			got := m.isWholeLineLink(tc.text, mark)

			// then
			assert.Equal(t, tc.want, got)
		})
	}
}
