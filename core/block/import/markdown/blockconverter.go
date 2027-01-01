package markdown

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/text/unicode/norm"

	"github.com/globalsign/mgo/bson"

	"github.com/anyproto/anytype-heart/core/block/import/common"
	"github.com/anyproto/anytype-heart/core/block/import/common/source"
	"github.com/anyproto/anytype-heart/core/block/import/markdown/anymark"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/core"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/pkg/lib/schema/yaml"
	textutil "github.com/anyproto/anytype-heart/util/text"
)

type mdConverter struct {
	tempDirProvider core.TempDirProvider
	schemaImporter  *SchemaImporter       // Optional schema importer for property resolution
	yamlResolver    *YAMLPropertyResolver // Resolver for consistent property keys when no schema
}

type FileInfo struct {
	os.FileInfo
	OriginalPath          string // may be not unicode NFC-normalized. use it to get original file name
	HasInboundLinks       bool
	PageID                string
	IsRootFile            bool
	IsRootDirPage         bool
	Title                 string
	TitleUnique           string
	ParsedBlocks          []*model.Block
	CollectionsObjectsIds []string
	YAMLDetails           *domain.Details
	YAMLProperties        []yaml.Property
	ObjectTypeName        string // Name of the object type from YAML "type" property
}

func newMDConverter(tempDirProvider core.TempDirProvider) *mdConverter {
	return &mdConverter{
		tempDirProvider: tempDirProvider,
		yamlResolver:    NewYAMLPropertyResolver(),
	}
}

// SetSchemaImporter sets the schema importer for property resolution
func (m *mdConverter) SetSchemaImporter(si *SchemaImporter) {
	m.schemaImporter = si
}

// GetYAMLResolver returns the YAML property resolver
func (m *mdConverter) GetYAMLResolver() *YAMLPropertyResolver {
	return m.yamlResolver
}

func (m *mdConverter) markdownToBlocks(importPath string, importSource source.Source, allErrors *common.ConvertError, createDirectoryPages bool) *fileContainer {
	files := m.processFiles(importPath, allErrors, importSource)
	if files == nil {
		// processFiles found no markdown files and recorded the error
		return nil
	}

	// Create directory pages if requested
	if createDirectoryPages {
		m.createDirectoryPages(importPath, files)
	}

	log.Debug("2. DirWithMarkdownToBlocks: MarkdownToBlocks completed")

	return files
}

func (m *mdConverter) processFiles(importPath string, allErrors *common.ConvertError, importSource source.Source) *fileContainer {
	if importSource.CountFilesWithGivenExtensions([]string{".md"}) == 0 {
		allErrors.Add(noMarkdownFilesError(importSource))
		return nil
	}
	fileInfo := m.getFileInfo(importSource, allErrors)
	for name, file := range fileInfo.byPath {
		m.processBlocks(name, file, fileInfo, importSource)
		for _, b := range file.ParsedBlocks {
			m.processFileBlock(b, importSource, importPath, fileInfo)
		}
	}
	return fileInfo
}

// noMarkdownFilesError returns the error for an import source that holds no
// markdown files. A directory or ZIP archive has its own error. A selected
// file, such as a single CSV, has none, so it is reported like a directory
// without markdown files: that is also what selecting several CSV files from
// one folder reports.
func noMarkdownFilesError(importSource source.Source) error {
	if err := common.ErrorBySourceType(importSource); err != nil {
		return err
	}
	return fmt.Errorf("selected file is not markdown: %w", common.ErrFileImportNoObjectsInDirectory)
}

type fileContainer struct {
	// byName maps a file name to the file's key in byPath. When files in
	// different folders share a name, it holds only one of them.
	byName map[string]string
	byPath map[string]*FileInfo
}

func (fc *fileContainer) setFile(path string, file *FileInfo) {
	fc.byPath[path] = file
	fc.byName[filepath.Base(path)] = path
	fc.byName[filepath.Base(file.OriginalPath)] = path
}

func (m *mdConverter) getFileInfo(importSource source.Source, allErrors *common.ConvertError) *fileContainer {
	fileInfo := &fileContainer{
		byName: make(map[string]string),
		byPath: make(map[string]*FileInfo),
	}
	if iterateErr := importSource.Iterate(func(fileName string, fileReader io.ReadCloser) (isContinue bool) {
		if err := m.fillFilesInfo(importSource, fileInfo.byPath, fileName, fileReader); err != nil {
			allErrors.Add(err)
			if allErrors.ShouldAbortImport(0, model.Import_Markdown) {
				return false
			}
		}
		return true
	}); iterateErr != nil {
		allErrors.Add(iterateErr)
	}

	for path, info := range fileInfo.byPath {
		fileInfo.byName[filepath.Base(info.OriginalPath)] = path
		fileInfo.byName[filepath.Base(path)] = path
	}
	return fileInfo
}

func (m *mdConverter) fillFilesInfo(importSource source.Source, fileInfo map[string]*FileInfo, path string, rc io.ReadCloser) error {
	normalizedPath := normalizePath(path)
	fileInfo[normalizedPath] = &FileInfo{OriginalPath: path}
	if err := m.createBlocksFromFile(importSource, normalizedPath, rc, fileInfo); err != nil {
		log.Errorf("failed to create blocks from file: %s", err)
		return err
	}
	return nil
}

func (m *mdConverter) processBlocks(shortPath string, file *FileInfo, files *fileContainer, importSource source.Source) {
	tableCells := tableCellIds(file.ParsedBlocks)
	for _, block := range file.ParsedBlocks {
		_, inTable := tableCells[block.Id]
		m.processTextBlock(block, files, importSource, !inTable)
	}
	m.processLinkBlock(shortPath, file, files)
}

func (m *mdConverter) processTextBlock(block *model.Block, files *fileContainer, importSource source.Source, outsideTable bool) {
	txt := block.GetText()
	if txt != nil && txt.Marks != nil {
		replaceable := outsideTable && canReplaceTextBlock(txt)
		if len(txt.Marks.Marks) == 1 && txt.Marks.Marks[0].Type == model.BlockContentTextMark_Link {
			m.handleSingleMark(block, files, importSource, replaceable)
		} else {
			m.handleMultipleMarks(block, files, importSource, replaceable)
		}
	}
}

// canReplaceTextBlock reports whether a text block that is only a link may be
// replaced by a bookmark, file or link block. Only a plain paragraph may: a
// checkbox, list item, heading, quote, toggle or callout would lose its style,
// checked state and label. Its link must also be the only link, object or
// mention mark, or the others would be lost; formatting marks are fine.
func canReplaceTextBlock(txt *model.BlockContentText) bool {
	if txt.Style != model.BlockContentText_Paragraph {
		return false
	}
	links := 0
	for _, mark := range txt.GetMarks().GetMarks() {
		switch mark.Type {
		case model.BlockContentTextMark_Link:
			links++
		case model.BlockContentTextMark_Object, model.BlockContentTextMark_Mention:
			return false
		}
	}
	return links == 1
}

// tableCellIds returns the ids of the table cells among blocks. A cell keeps
// its text even when its whole value is a link.
func tableCellIds(blocks []*model.Block) map[string]struct{} {
	cells := make(map[string]struct{})
	for _, b := range blocks {
		if b.GetTableRow() == nil {
			continue
		}
		for _, id := range b.ChildrenIds {
			cells[id] = struct{}{}
		}
	}
	return cells
}

// isWebURL reports whether s is an http or https address. The scheme may be
// in any letter case. A Windows path such as C:\notes.md is not an address.
func isWebURL(s string) bool {
	return hasPrefixFold(s, "http://") || hasPrefixFold(s, "https://")
}

func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

func normalizePath(path string) string {
	if isWebURL(path) {
		// Return URLs as they are, no normalization needed
		return path
	}
	// Normalize the path to ensure consistent formatting
	// This is important for matching file names across different systems
	return norm.NFC.String(filepath.Clean(path))
}

// findCommonPrefix finds the common directory prefix of two paths
func findCommonPrefix(path1, path2 string) string {
	// Handle empty paths
	if path1 == "" || path2 == "" {
		return ""
	}

	// Clean paths
	path1 = filepath.Clean(path1)
	path2 = filepath.Clean(path2)

	// Split paths into components
	sep := string(filepath.Separator)
	parts1 := strings.Split(path1, sep)
	parts2 := strings.Split(path2, sep)

	// Handle absolute paths on Unix-like systems
	if path1 != "" && path1[0] == filepath.Separator && parts1[0] == "" {
		parts1 = parts1[1:]
	}
	if path2 != "" && path2[0] == filepath.Separator && parts2[0] == "" {
		parts2 = parts2[1:]
	}

	// Find common prefix
	var common []string
	for i := 0; i < len(parts1) && i < len(parts2); i++ {
		if parts1[i] == parts2[i] && parts1[i] != "" {
			common = append(common, parts1[i])
		} else {
			break
		}
	}

	if len(common) == 0 {
		return ""
	}

	result := filepath.Join(common...)
	// Handle absolute paths
	if filepath.IsAbs(path1) && filepath.IsAbs(path2) {
		result = string(filepath.Separator) + result
	}
	return result
}

// handleSingleMark resolves the only mark of a block, a link. replaceable says
// whether the block may be replaced by a bookmark, file or link block.
func (m *mdConverter) handleSingleMark(block *model.Block, files *fileContainer, importSource source.Source, replaceable bool) {
	txt := block.GetText()
	mark := txt.Marks.Marks[0]
	link := normalizePath(mark.Param)

	wholeLineLink := replaceable && m.isWholeLineLink(txt.Text, mark)
	ext := filepath.Ext(link)

	if ext == "" || strings.Contains(ext, " ") {
		link += ".md"
	}

	link = m.getOriginalName(link, importSource)
	if path, file := findFile(files, link); file != nil {
		switch {
		case strings.EqualFold(ext, ".csv"):
			mark.Type = model.BlockContentTextMark_Mention
			mark.Param = link
			// path is where the CSV was found; it differs from link when the
			// CSV was found by its file name.
			m.processCSVFileLink(block, files, path, file, wholeLineLink)
			return
		case strings.EqualFold(ext, ".md"):
			// only convert if this is the only link in the row
			mark.Type = model.BlockContentTextMark_Mention
			mark.Param = link
			m.convertToAnytypeLinkBlock(block, wholeLineLink)
		case replaceable:
			block.Content = anymark.ConvertTextToFile(link)
		}
		file.HasInboundLinks = true
	} else if wholeLineLink {
		m.convertTextToBookmark(mark.Param, block)
	}
}

// handleMultipleMarks resolves every link mark of a block until one of them
// replaces the block.
func (m *mdConverter) handleMultipleMarks(block *model.Block, files *fileContainer, importSource source.Source, replaceable bool) {
	txt := block.GetText()
	for _, mark := range txt.Marks.Marks {
		if mark.Type == model.BlockContentTextMark_Link {
			if replaced := m.handleSingleLinkMark(block, files, mark, txt, importSource, replaceable); replaced {
				return
			}
		}
	}
}

// handleSingleLinkMark resolves one link mark and reports whether it replaced
// the block.
func (m *mdConverter) handleSingleLinkMark(block *model.Block, files *fileContainer, mark *model.BlockContentTextMark, txt *model.BlockContentText, importSource source.Source, replaceable bool) bool {
	isWholeLink := replaceable && m.isWholeLineLink(txt.Text, mark)
	link := normalizePath(mark.Param)
	ext := filepath.Ext(link)
	if ext == "" || strings.Contains(ext, " ") {
		link += ".md"
	}

	link = m.getOriginalName(link, importSource)
	ext = filepath.Ext(link)
	if _, file := findFile(files, link); file != nil {
		file.HasInboundLinks = true
		if strings.EqualFold(ext, ".md") || strings.EqualFold(ext, ".csv") {
			mark.Type = model.BlockContentTextMark_Mention
			mark.Param = link
			return false
		}
		if isWholeLink {
			block.Content = anymark.ConvertTextToFile(link)
			return true
		}
	} else if isWholeLink {
		return m.convertTextToBookmark(mark.Param, block)
	}
	return false
}

// isWholeLineLink reports whether the link mark covers the whole text apart from
// surrounding whitespace. Mark ranges count UTF-16 units, so the text is sliced
// in the same units: counting runes made a link whose label holds an emoji and
// that is followed by text look like a whole-line link, because the emoji is two
// units but one rune. The range is clamped to the text, and an empty or reversed
// range is not a link at all.
func (m *mdConverter) isWholeLineLink(text string, mark *model.BlockContentTextMark) bool {
	if mark.GetRange() == nil {
		return false
	}
	units := textutil.StrToUTF16(text)
	from := min(max(int(mark.Range.From), 0), len(units))
	to := min(max(int(mark.Range.To), 0), len(units))
	if from >= to {
		return false
	}
	return strings.TrimSpace(textutil.UTF16ToStr(units[:from])) == "" &&
		strings.TrimSpace(textutil.UTF16ToStr(units[to:])) == ""
}

func (m *mdConverter) convertToAnytypeLinkBlock(block *model.Block, wholeLineLink bool) {
	if wholeLineLink {
		m.convertTextToPageLink(block)
	} else {
		m.convertTextToPageMention(block)
	}
}

// processCSVFileLink turns a block that links to a CSV file into a link or
// mention of it and marks the CSV and the pages of its rows as linked.
// csvPath and csvFile are the CSV the link was resolved to, which may have
// been found by its file name; the rows are the md files in the folder named
// after csvPath. Only a lower-case .csv is trimmed: any other CSV stays a
// page that links to its rows itself (processLinkBlock).
func (m *mdConverter) processCSVFileLink(block *model.Block, files *fileContainer, csvPath string, csvFile *FileInfo, wholeLineLink bool) {
	csvDir := strings.TrimSuffix(csvPath, ".csv")
	for name, file := range files.byPath {
		// set HasInboundLinks for all CSV-origin md files
		fileExt := filepath.Ext(name)
		if filepath.Dir(name) == csvDir && strings.EqualFold(fileExt, ".md") {
			file.HasInboundLinks = true
		}
	}
	m.convertToAnytypeLinkBlock(block, wholeLineLink)
	csvFile.HasInboundLinks = true
}

// findFile returns the file that name refers to and its key in files.byPath.
// It looks the name up as a path first and then by file name, so the key may
// differ from name. It returns a nil file when nothing matches.
func findFile(files *fileContainer, name string) (string, *FileInfo) {
	if name == "" {
		return "", nil
	}
	// Check if the file exists in the map by its original path
	if file, exists := files.byPath[name]; exists {
		return name, file
	}
	if isWebURL(name) {
		// If it's a URL, we can't find it by path, so return nil
		return "", nil
	}
	// If not found, try to find it by base name
	return findPathByBaseName(files, name)
}

func findPathByBaseName(files *fileContainer, name string) (string, *FileInfo) {
	name = filepath.Base(name)
	if path, exists := files.byName[name]; exists {
		if file := files.byPath[path]; file != nil {
			return path, file
		}
	}
	log.Debugf("file %s not found in files map", name)
	return "", nil
}

func (m *mdConverter) processFileBlock(block *model.Block, importedSource source.Source, importPath string, files *fileContainer) {
	if f := block.GetFile(); f != nil {
		if block.Id == "" {
			block.Id = bson.NewObjectId().Hex()
		}
		var err error
		name := f.Name
		if filePath, file := findFile(files, name); file != nil {
			if strings.EqualFold(filepath.Ext(filePath), ".csv") {
				// linkPagesWithRootFile uses the source key to replace this
				// block with a link to the CSV's imported object.
				f.Name = filePath
				return
			}
			originalPath := file.OriginalPath
			if _, localDirectory := importedSource.(*source.Directory); localDirectory {
				originalPath, err = filepath.Abs(originalPath)
			}
			if err == nil {
				name, _, err = common.ProvideFileName(originalPath, importedSource, importPath, m.tempDirProvider)
			} else {
				name = ""
			}
			if err != nil {
				log.Errorf("failed to update file block, %v", err)
			}
		} else {
			// If it's a URL, preserve it; otherwise clear it
			if !strings.HasPrefix(name, "http://") && !strings.HasPrefix(name, "https://") {
				name = ""
			}
		}
		block.GetFile().Name = name
	}
}

func (m *mdConverter) processLinkBlock(shortPath string, file *FileInfo, files *fileContainer) {
	ext := filepath.Ext(shortPath)
	if !strings.EqualFold(ext, ".csv") {
		return
	}
	dependentFilesDir := strings.TrimSuffix(shortPath, ext)
	for targetName, targetFile := range files.byPath {
		fileExt := filepath.Ext(targetName)
		if filepath.Dir(targetName) == dependentFilesDir && strings.EqualFold(fileExt, ".md") {
			if !targetFile.HasInboundLinks {
				file.ParsedBlocks = append(file.ParsedBlocks, &model.Block{
					Id: bson.NewObjectId().Hex(),
					Content: &model.BlockContentOfLink{Link: &model.BlockContentLink{
						TargetBlockId: targetName,
						Style:         model.BlockContentLink_Page,
					}},
				})
				targetFile.HasInboundLinks = true
			}
		}
	}
}

func (m *mdConverter) convertTextToPageLink(block *model.Block) {
	block.Content = &model.BlockContentOfLink{
		Link: &model.BlockContentLink{
			TargetBlockId: block.GetText().Marks.Marks[0].Param,
			Style:         model.BlockContentLink_Page,
		},
	}
}

// convertTextToBookmark replaces the block with a bookmark to url and reports
// whether it did: url must be a web address. Callers check canReplaceTextBlock.
func (m *mdConverter) convertTextToBookmark(url string, block *model.Block) bool {
	if !anymark.IsUrl(url) {
		return false
	}

	block.Content = &model.BlockContentOfBookmark{
		Bookmark: &model.BlockContentBookmark{
			Url: url,
		},
	}
	return true
}

func (m *mdConverter) convertTextToPageMention(block *model.Block) {
	for _, mark := range block.GetText().Marks.Marks {
		if mark.Type != model.BlockContentTextMark_Link {
			continue
		}
		mark.Type = model.BlockContentTextMark_Mention
	}
}

func (m *mdConverter) createBlocksFromFile(importSource source.Source, filePath string, f io.ReadCloser, files map[string]*FileInfo) error {
	if importSource.IsRootFile(filePath) {
		files[filePath].IsRootFile = true
	}
	if filepath.Ext(filePath) == ".md" {
		b, err := io.ReadAll(f)
		if err != nil {
			return err
		}

		// Extract and parse YAML front matter
		frontMatter, markdownContent, err := yaml.ExtractYAMLFrontMatter(b)
		if err != nil {
			log.Warnf("failed to extract YAML front matter: %s", err)
			// Continue with original content
			markdownContent = b
		}

		// Parse YAML front matter if present
		if len(frontMatter) > 0 {
			var yamlResult *yaml.ParseResult
			var err error

			// Get base directory of the file for relative path resolution
			baseDir := filepath.Dir(filePath)

			// Use appropriate resolver based on schema availability
			if m.schemaImporter != nil && m.schemaImporter.HasSchemas() {
				// Use schema importer as resolver
				yamlResult, err = yaml.ParseYAMLFrontMatterWithResolverAndPath(frontMatter, m.schemaImporter, baseDir)
			} else {
				// Use YAML resolver for consistent property keys across files
				yamlResult, err = yaml.ParseYAMLFrontMatterWithResolverAndPath(frontMatter, m.yamlResolver, baseDir)
			}

			if err != nil {
				log.Warnf("failed to parse YAML front matter: %s", err)
			} else if yamlResult != nil {
				files[filePath].YAMLDetails = yamlResult.Details
				files[filePath].YAMLProperties = yamlResult.Properties
				files[filePath].ObjectTypeName = yamlResult.ObjectType
			}
		}

		files[filePath].ParsedBlocks, _, err = anymark.MarkdownToBlocks(markdownContent, filepath.Dir(filePath), nil)
		if err != nil {
			log.Errorf("failed to read blocks: %s", err)
		}
	}
	return nil
}

func (m *mdConverter) getOriginalName(link string, importSource source.Source) string {
	if originalFileNameGetter, ok := importSource.(source.OriginalFileNameGetter); ok {
		return originalFileNameGetter.GetFileOriginalName(link)
	}
	return link
}

// createDirectoryPages creates a page for each directory level (including root) in the import
// Each directory page contains block links to nested pages and subdirectories
func (m *mdConverter) createDirectoryPages(importPath string, files *fileContainer) {
	rootPath := m.findRootPath(files)
	dirStructure := m.buildDirectoryStructure(files, rootPath)

	// For zip files with single root directory, collapse it
	if shouldCollapseRoot(rootPath, files) {
		rootPath = ""
		dirStructure = m.buildDirectoryStructure(files, rootPath)
	}

	// Create a page for each directory
	for dirPath, children := range dirStructure {
		if shouldSkipDirectory(dirPath, rootPath) {
			continue
		}

		dirPage := m.createDirectoryPage(dirPath, rootPath, children, files, dirStructure)
		files.setFile(dirPath, dirPage)
	}
}

// findRootPath finds the common root directory of all files
func (m *mdConverter) findRootPath(files *fileContainer) string {
	var paths []string
	for _, file := range files.byPath {
		paths = append(paths, filepath.Dir(file.OriginalPath))
	}

	if len(paths) == 0 {
		return ""
	}

	root := paths[0]
	for _, path := range paths[1:] {
		root = findCommonPrefix(root, path)
	}

	if root == "." || root == "" {
		return ""
	}
	return root
}

// buildDirectoryStructure creates a map of directory paths to their children
func (m *mdConverter) buildDirectoryStructure(files *fileContainer, rootPath string) map[string][]string {
	dirStructure := make(map[string][]string)
	dirStructure[rootPath] = []string{}

	// If we're collapsing root (rootPath is ""), we need to strip the common prefix
	commonPrefix := ""
	if rootPath == "" && shouldCollapseRoot(m.findRootPath(files), files) {
		// Find the common directory that we're collapsing
		for _, file := range files.byPath {
			parts := strings.Split(file.OriginalPath, string(filepath.Separator))
			if len(parts) > 0 && parts[0] != "" && parts[0] != "." {
				commonPrefix = parts[0]
				break
			}
		}
	}

	for filePath, file := range files.byPath {
		if !isMarkdownOrCSV(file.OriginalPath) {
			continue
		}

		// Determine the directory path relative to root
		dir := m.getRelativeDir(file.OriginalPath, rootPath, commonPrefix)

		// Add file to its directory
		dirStructure[dir] = append(dirStructure[dir], filePath)

		// Create parent directory entries
		m.createParentDirs(dir, rootPath, dirStructure)
	}

	return dirStructure
}

// getRelativeDir returns the directory path relative to the root
func (m *mdConverter) getRelativeDir(filePath, rootPath, commonPrefix string) string {
	// If we have a common prefix to strip (for collapsed roots)
	if commonPrefix != "" {
		filePath = strings.TrimPrefix(filePath, commonPrefix+string(filepath.Separator))
	}

	dir := filepath.Dir(filePath)

	if rootPath == "" {
		if dir == "." {
			return ""
		}
		return dir
	}

	// For zip imports with common prefix
	if !filepath.IsAbs(rootPath) && strings.HasPrefix(filePath, rootPath+string(filepath.Separator)) {
		trimmed := strings.TrimPrefix(filePath, rootPath+string(filepath.Separator))
		dir = filepath.Dir(trimmed)
		if dir == "." {
			return ""
		}
		return dir
	}

	// For regular path imports
	if rootPath != "" && dir != rootPath {
		relPath, err := filepath.Rel(rootPath, dir)
		if err == nil && !strings.HasPrefix(relPath, "..") {
			if relPath == "." {
				return rootPath
			}
			return relPath
		}
	}

	return dir
}

// createParentDirs ensures all parent directories exist in the structure
func (m *mdConverter) createParentDirs(dir, rootPath string, dirStructure map[string][]string) {
	current := dir
	for current != rootPath && current != "" && current != "." && current != "/" {
		parent := m.getParentDir(current, rootPath)

		// Add current to parent's children if not already there
		if !contains(dirStructure[parent], current) {
			dirStructure[parent] = append(dirStructure[parent], current)
		}

		if parent == rootPath {
			break
		}
		current = parent
	}
}

// getParentDir returns the parent directory path
func (m *mdConverter) getParentDir(dir, rootPath string) string {
	if rootPath != "" && !strings.Contains(dir, string(filepath.Separator)) {
		// Direct child of root
		return rootPath
	}

	parent := filepath.Dir(dir)
	if parent == "." {
		if rootPath != "" {
			return rootPath
		}
		return ""
	}
	return parent
}

// shouldCollapseRoot checks if we should collapse a single root directory (common in zip files)
func shouldCollapseRoot(rootPath string, files *fileContainer) bool {
	if rootPath == "" || filepath.IsAbs(rootPath) {
		return false
	}

	// Check if all files share the same top-level directory
	var commonDir string
	for _, file := range files.byPath {
		parts := strings.Split(file.OriginalPath, string(filepath.Separator))
		if len(parts) == 0 {
			return false
		}

		if commonDir == "" {
			commonDir = parts[0]
		} else if parts[0] != commonDir {
			return false
		}
	}

	return commonDir != "" && commonDir != "."
}

// shouldSkipDirectory checks if a directory should be skipped
func shouldSkipDirectory(dirPath, rootPath string) bool {
	if dirPath == rootPath {
		return false // Never skip root
	}

	dirName := filepath.Base(dirPath)
	return strings.HasPrefix(dirName, ".") // Skip hidden directories
}

// createDirectoryPage creates a FileInfo for a directory page
func (m *mdConverter) createDirectoryPage(dirPath, rootPath string, children []string, files *fileContainer, dirStructure map[string][]string) *FileInfo {
	displayName := m.getDirectoryDisplayName(dirPath, rootPath)
	blocks := m.createChildLinks(children, files, dirStructure)

	dirFile := &FileInfo{
		Title:           displayName,
		ParsedBlocks:    blocks,
		HasInboundLinks: true,
		YAMLDetails:     domain.NewDetails(),
		IsRootDirPage:   dirPath == rootPath,
	}

	// Set basic properties
	dirFile.YAMLDetails.SetString(domain.RelationKey(bundle.RelationKeyName.String()), displayName)
	dirFile.YAMLDetails.SetString(domain.RelationKey(bundle.RelationKeyIconEmoji.String()), "📂")

	return dirFile
}

// getDirectoryDisplayName returns the display name for a directory
func (m *mdConverter) getDirectoryDisplayName(dirPath, rootPath string) string {
	if dirPath == rootPath {
		name := filepath.Base(rootPath)
		if name == "." || name == "/" || name == "" {
			return rootCollectionName
		}
		return name
	}
	return filepath.Base(dirPath)
}

// createChildLinks creates block links for all children in a directory
func (m *mdConverter) createChildLinks(children []string, files *fileContainer, dirStructure map[string][]string) []*model.Block {
	// Sort children: directories first, then files
	sortedChildren := m.sortChildren(children, dirStructure)

	var blocks []*model.Block
	for _, childPath := range sortedChildren {
		if _, isDir := dirStructure[childPath]; isDir {
			// Skip hidden directories
			if strings.HasPrefix(filepath.Base(childPath), ".") {
				continue
			}
			blocks = append(blocks, m.createDirectoryLink(childPath))
		} else if file, exists := files.byPath[childPath]; exists {
			blocks = append(blocks, m.createFileLink(childPath, file))
		}
	}

	return blocks
}

// sortChildren sorts children with directories first, then files, both alphabetically
func (m *mdConverter) sortChildren(children []string, dirStructure map[string][]string) []string {
	sorted := make([]string, len(children))
	copy(sorted, children)

	sort.Slice(sorted, func(i, j int) bool {
		_, iIsDir := dirStructure[sorted[i]]
		_, jIsDir := dirStructure[sorted[j]]

		if iIsDir != jIsDir {
			return iIsDir // Directories first
		}
		return sorted[i] < sorted[j] // Alphabetical
	})

	return sorted
}

// createDirectoryLink creates a link block for a subdirectory
func (m *mdConverter) createDirectoryLink(dirPath string) *model.Block {
	return &model.Block{
		Id: bson.NewObjectId().Hex(),
		Content: &model.BlockContentOfLink{
			Link: &model.BlockContentLink{
				CardStyle:     model.BlockContentLink_Inline,
				IconSize:      model.BlockContentLink_SizeSmall,
				TargetBlockId: dirPath,
				Style:         model.BlockContentLink_Page,
			},
		},
	}
}

// createFileLink creates a link block for a file
func (m *mdConverter) createFileLink(filePath string, file *FileInfo) *model.Block {
	fileName := file.Title
	if fileName == "" {
		fileName = filepath.Base(filePath)
		if strings.HasSuffix(fileName, ".md") {
			fileName = fileName[:len(fileName)-3]
		}
	}

	return &model.Block{
		Id: bson.NewObjectId().Hex(),
		Content: &model.BlockContentOfLink{
			Link: &model.BlockContentLink{
				TargetBlockId: filePath,
				Style:         model.BlockContentLink_Page,
				CardStyle:     model.BlockContentLink_Card,
				Description:   model.BlockContentLink_Content,
				IconSize:      model.BlockContentLink_SizeMedium,
			},
		},
	}
}

// Helper functions
func isMarkdownOrCSV(path string) bool {
	ext := filepath.Ext(path)
	return ext == ".md" || ext == ".csv"
}

func contains(slice []string, item string) bool {
	for _, s := range slice {
		if s == item {
			return true
		}
	}
	return false
}
