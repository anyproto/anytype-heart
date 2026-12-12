package clipboard

import (
	"encoding/base64"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/samber/lo"

	"github.com/anyproto/anytype-heart/core/block/editor/state"
	"github.com/anyproto/anytype-heart/core/block/editor/template"
	"github.com/anyproto/anytype-heart/core/block/simple"
	"github.com/anyproto/anytype-heart/core/block/simple/table"
	"github.com/anyproto/anytype-heart/core/block/simple/text"
	"github.com/anyproto/anytype-heart/pb"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/util/pbtypes"
	textutil "github.com/anyproto/anytype-heart/util/text"
)

const base64ImagePrefix = "data:image"
const base64Prefix = ";base64,"

type pasteCtrl struct {
	// doc state
	s *state.State
	// paste state
	ps       *state.State
	mode     pasteMode
	selIds   []string
	selRange model.Range

	caretPos  int32
	uploadArr []pb.RpcBlockUploadRequest
	blockIds  []string

	// formerly-empty focused block that got paste content written in place;
	// forked to a fresh id at the end of Exec (see forkFilledEmptyBlock)
	filledEmptyBlockId string

	// children of the dropped first pasted block, to be re-parented onto the focused
	// block that took its place once they are in the document (see adoptPastedChildren)
	adoptedChildIds []string
	adoptParentId   string

	// the paste goes above the focused block rather than below it (see singleRange)
	pasteAbove bool
}

type pasteMode struct {
	removeSelection            bool
	multiRange                 bool
	singleRange                bool
	intoBlock                  bool
	intoBlockCopyStyle         bool
	intoBlockMergeWithoutStyle bool
	intoTableCell              bool
	textBuf                    string
}

// Exec runs the paste operation: determines the paste mode via configure, executes the
// mode-specific handler (multiRange / intoTableCell / intoCodeBlock / intoBlock /
// singleRange), then inserts remaining paste blocks under the selection, removes replaced
// blocks, normalizes styles, and collects file upload requests.
func (p *pasteCtrl) Exec(req *pb.RpcBlockPasteRequest) (err error) {
	if err = p.configure(req); err != nil {
		return
	}
	if p.mode.multiRange {
		if err = p.multiRange(); err != nil {
			return
		}
	} else if p.mode.intoTableCell {
		if err = p.intoTableCell(); err != nil {
			return
		}
	} else if p.mode.intoBlockMergeWithoutStyle {
		if err = p.intoCodeBlock(); err != nil {
			return
		}
	} else if p.mode.intoBlock {
		if err = p.intoBlock(); err != nil {
			return
		}
	} else if p.mode.singleRange {
		if err = p.singleRange(); err != nil {
			return
		}
	}
	if err = p.insertUnderSelection(); err != nil {
		return
	}
	if err = p.adoptPastedChildren(); err != nil {
		return
	}
	if p.mode.removeSelection {
		p.removeSelection()
	}
	if err = p.forkFilledEmptyBlock(); err != nil {
		return
	}
	p.normalize()
	p.processFiles()
	return
}

// forkFilledEmptyBlock re-creates a formerly-empty block that paste filled in
// place under a fresh id. An empty block is a shared LWW register: its id is
// known to all peers, so concurrent first-writes into it clobber each other.
// A fresh id turns the concurrent case into two independent creates — both
// texts survive the merge. The new id is prepended to blockIds so the client
// re-targets focus from the replaced block.
func (p *pasteCtrl) forkFilledEmptyBlock() (err error) {
	if p.filledEmptyBlockId == "" {
		return nil
	}
	old := p.s.Pick(p.filledEmptyBlockId)
	if old == nil {
		return nil
	}
	m := old.Copy().Model()
	m.Id = ""
	forked := simple.New(m)
	p.s.Add(forked)
	if err = p.s.InsertTo(p.filledEmptyBlockId, model.Block_Top, forked.Model().Id); err != nil {
		return fmt.Errorf("insert forked block: %w", err)
	}
	p.s.Unlink(p.filledEmptyBlockId)
	p.blockIds = append([]string{forked.Model().Id}, p.blockIds...)
	return nil
}

// configure determines the paste mode based on the request parameters:
//   - FocusedBlockId set → singleRange mode (cursor is inside a block). Also sets
//     IsPartOfBlock = true so that single-text-block paste routes to intoBlock.
//     If the focused block is a table cell, switches to intoTableCell to flatten it while
//     keeping the formatting of paragraph text; if it is Code, switches to intoCodeBlock.
//   - Multiple selIds → multiRange mode (several blocks selected for replacement).
//   - Single text block in paste state + IsPartOfBlock → intoBlock mode (merge inline).
//   - Otherwise stays in singleRange mode (split at cursor, insert paste blocks in between).
//
// intoBlockCopyStyle is set to true unless the paste content has Title/Description style
// or the target is a required block (title, description), in which case the target's
// style is preserved.
func (p *pasteCtrl) configure(req *pb.RpcBlockPasteRequest) (err error) {
	if req.SelectedTextRange != nil {
		p.selRange = *req.SelectedTextRange
	}
	p.selIds = req.SelectedBlockIds
	if req.FocusedBlockId != "" {
		p.selIds = append([]string{req.FocusedBlockId}, p.selIds...)
		p.mode.singleRange = true
		req.IsPartOfBlock = true
		if firstSelText := p.getFirstSelectedText(); firstSelText != nil {
			isCode := firstSelText.Model().GetText().Style == model.BlockContentText_Code
			// IsTableCell only checks the shape of the id, so a Code block whose id happens to
			// have that shape must still paste as code, without the cell's rich formatting.
			p.mode.intoTableCell = !isCode && table.IsTableCell(firstSelText.Model().Id)
			p.mode.intoBlockMergeWithoutStyle = isCode || p.mode.intoTableCell
			if p.mode.intoBlockMergeWithoutStyle {
				p.mode.textBuf = req.TextSlot
				p.mode.removeSelection = false
				return
			}
		}
	} else {
		p.mode.removeSelection = true
	}
	selRangeNotEmpty := p.selRange.From+p.selRange.To > 0
	if !req.IsPartOfBlock && selRangeNotEmpty {
		req.IsPartOfBlock = true
	}
	p.mode.multiRange = len(p.selIds) > 1
	if !p.mode.multiRange {
		var (
			textCount, nonTextCount int
		)
		if err = p.ps.Iterate(func(b simple.Block) (isContinue bool) {
			if b.Model().Id != p.ps.RootId() {
				if _, ok := b.(text.Block); ok {
					textCount++
				} else {
					nonTextCount++
				}
			}
			return true
		}); err != nil {
			return
		}

		selectedText := p.getFirstSelectedText()
		p.mode.intoBlockCopyStyle = !(isSpecificStyle(p.getFirstPasteText()) || isRequiredBlock(selectedText))

		if selectedText != nil && textCount == 1 && nonTextCount == 0 && req.IsPartOfBlock {
			p.mode.intoBlock = true
		} else {
			p.mode.intoBlock = selectedText != nil && selectedText.Model().GetText().Style == model.BlockContentText_Code
		}
	} else {
		p.mode.singleRange = false
	}
	return
}

// isSpecificStyle returns true if the block has a Title or Description style.
// Used to prevent copying these internal styles when pasting into regular blocks.
func isSpecificStyle(block text.Block) bool {
	if block == nil {
		return false
	}
	return lo.Contains([]model.BlockContentTextStyle{
		model.BlockContentText_Description,
		model.BlockContentText_Title,
	}, block.Model().GetText().Style)

}

func isRequiredBlock(block text.Block) bool {
	return block != nil && state.IsRequiredBlockId(block.Model().Id)
}

func (p *pasteCtrl) getFirstSelectedText() text.Block {
	if len(p.selIds) > 0 {
		b := p.s.Get(p.selIds[0])
		if b != nil {
			tb, _ := b.(text.Block)
			return tb
		}
	}
	return nil
}

func (p *pasteCtrl) getLastSelectedText() text.Block {
	if len(p.selIds) > 1 {
		b := p.s.Get(p.selIds[len(p.selIds)-1])
		if b != nil {
			tb, _ := b.(text.Block)
			return tb
		}
	}
	return nil
}

func (p *pasteCtrl) getFirstPasteText() (tb text.Block) {
	p.ps.Iterate(func(b simple.Block) (isContinue bool) {
		if b.Model().Id != p.ps.RootId() {
			tb, _ = b.(text.Block)
			return false
		}
		return true
	})
	return
}

func (p *pasteCtrl) getLastPasteText() (tb text.Block) {
	var lastBlock simple.Block
	p.ps.Iterate(func(b simple.Block) (isContinue bool) {
		lastBlock = b
		return true
	})
	tb, _ = lastBlock.(text.Block)
	return
}

// singleRange handles pasting when the cursor is inside a single block (FocusedBlockId set)
// and the paste content has multiple blocks (so intoBlock mode was not chosen).
//
// It splits the focused block's text at the selection range via RangeSplit, producing:
//   - selText: text before the range (runes[:from]) — stays in the original block
//   - secondBlock: text after the range (runes[to:]) — inserted below
//
// Paste blocks from the paste state are then inserted between them by insertUnderSelection.
//
// Special cases:
//   - Header blocks (title/description): merge first paste text into the header, return early.
//   - Caret at the very start of a block with text, or a selection from there to the middle
//     of the text: the selected text, if any, is cut, the block keeps the rest, and the paste
//     blocks go above it. Splitting there would empty the block, and dropping the emptied
//     block would take its children with it (GO-7647).
//   - Originally empty blocks (wasEmpty), and blocks with children whose whole text the paste
//     replaces: merge first paste text content and marks into the block instead of deleting
//     it. This preserves the block's style (bullet, toggle, etc.) and children. When the
//     paste starts with a block that has no text, a block with children is kept, empty,
//     below the paste.
//   - Other blocks that became empty after split (an empty block with nothing of its own to
//     keep, or a block without children whose whole text is selected): mark for removal so
//     the paste content replaces the block.
func (p *pasteCtrl) singleRange() (err error) {
	var (
		selText     = p.getFirstSelectedText()
		secondBlock simple.Block
	)
	if selText == nil {
		return
	}

	targetId := selText.Model().Id
	// the length in UTF-16 units, compared with the range widened rather than narrowed
	textLen := textutil.UTF16RuneCountString(selText.GetText())
	from, to := int(p.selRange.From), int(p.selRange.To)
	// Checked before a branch is chosen: not every branch splits the block, which is where an
	// out-of-range selection used to be rejected.
	if from < 0 || from > to || to > textLen {
		return fmt.Errorf("paste over %d..%d of a %d-unit text: %w", from, to, textLen, text.ErrOutOfRange)
	}
	wasEmpty := textLen == 0
	// A split that starts at offset 0 leaves the focused block without any text, and an empty
	// block is dropped below, together with everything nested under it. Header blocks and
	// table cells take a paste their own way and are left to it.
	fromStartOfText := !wasEmpty && from == 0 &&
		!state.IsRequiredBlockId(targetId) && resolvePasteTarget(selText) == nil
	if fromStartOfText && to < textLen {
		// Text is left after the selection, so the block stays: its id, which peers and
		// links address, the rest of its text and marks, its style and its children. Only
		// the selected text, if any, goes. The caret goes to the end of the paste, which is
		// in another block, so it is reported through blockIds rather than as a position in
		// this one.
		if to > 0 {
			// the top block holds the selected text, which the paste replaces
			if _, err = selText.RangeSplit(0, p.selRange.To, true); err != nil {
				return fmt.Errorf("cut the selected text: %w", err)
			}
		}
		p.pasteAbove = true
		p.caretPos = -1
		return nil
	}
	replacesWholeText := fromStartOfText && to == textLen
	if secondBlock, err = selText.RangeSplit(p.selRange.From, p.selRange.To, false); err != nil {
		return
	}
	p.s.Add(secondBlock)

	if target := resolvePasteTarget(p.s.Get(targetId)); target != nil {
		return target.PasteInside(p.s, p.ps, secondBlock)
	}

	isPasteToHeader := state.IsRequiredBlockId(targetId)

	pos := model.Block_Bottom
	if isPasteToHeader {
		targetId = template.HeaderLayoutId
	}
	if err = p.s.InsertTo(targetId, pos, secondBlock.Model().Id); err != nil {
		return
	}
	if secondBlock.Model().GetText().Text == "" {
		p.s.Unlink(secondBlock.Model().Id)
	}
	firstPasteText := p.getFirstPasteText()
	if isPasteToHeader && selText.GetText() == "" {
		if firstPasteText != nil {
			selText.SetText(firstPasteText.GetText(), nil)
			// the pasted block is dropped, not its subtree: a header block cannot own
			// children, so they follow the header in the block's place
			if err = p.rehomeFirstPasteChildren(selText, firstPasteText); err != nil {
				return fmt.Errorf("paste into a header block: %w", err)
			}
			p.ps.Unlink(firstPasteText.Model().Id)
			return
		}
		return
	}
	if selText.GetText() == "" {
		p.mode.removeSelection = true
		// Reusing the focused block silently flattens the first pasted block: only text
		// and marks are carried over, so style, checked, colors, code language and
		// children stay behind. Skip the reuse for a block that holds nothing a user put
		// there and drop it instead, so the paste blocks land untouched. removeSelection
		// unlinks it, so GO-7311's promise that no stray empty paragraph is left above
		// the pasted content still holds.
		//
		// Anything the user did set keeps the old behaviour — in particular a style of
		// its own, which is the GO-6615 "Keep target toggle block" intent.
		//
		// A paste over the whole text of a block that has children keeps the block too,
		// with its id, style and children, and writes the first pasted line into it
		// (GO-7647); dropping it would take the children along. A block without children
		// is replaced by the pasted blocks, which then keep their own style and state.
		hasChildren := len(selText.Model().ChildrenIds) > 0
		switch {
		case wasEmpty && firstPasteText != nil && !isDisposablePlaceholder(selText):
			p.mode.removeSelection = false
			selText.SetText("", nil)
			if _, err = selText.RangeTextPaste(0, 0, pbtypes.CopyBlock(firstPasteText.Model()), false); err != nil {
				return fmt.Errorf("write the first pasted line into the focused block: %w", err)
			}
			if err = p.rehomeFirstPasteChildren(selText, firstPasteText); err != nil {
				return
			}
			p.ps.Unlink(firstPasteText.Model().Id)
			// an empty block's id is shared with peers — fork it (never a
			// required block here: those returned earlier)
			p.filledEmptyBlockId = targetId
		case replacesWholeText && hasChildren && firstPasteText != nil:
			p.mode.removeSelection = false
			// Not SetText with the pasted marks: it normalizes link targets, which would
			// turn a relative "guide.md" into "http://guide.md". RangeTextPaste moves the
			// marks over as parsed, the way intoBlock writes a single pasted block, and works
			// from the pasted block's model, so it takes any kind of text block.
			selText.SetText("", nil)
			if _, err = selText.RangeTextPaste(0, 0, pbtypes.CopyBlock(firstPasteText.Model()), false); err != nil {
				return fmt.Errorf("write the first pasted line into the focused block: %w", err)
			}
			if err = p.rehomeFirstPasteChildren(selText, firstPasteText); err != nil {
				return
			}
			p.ps.Unlink(firstPasteText.Model().Id)
			// A block that had text is not the shared empty register the fork guards
			// against, so it keeps its id. It stands in for the first pasted block, and is
			// reported ahead of the ids insertUnderSelection adds for the rest.
			p.blockIds = append(p.blockIds, targetId)
		case (wasEmpty || replacesWholeText) && hasChildren:
			// The paste starts with a block that has no text to give this one (a file, a
			// bookmark), so there is nothing to merge. Keep the empty block below the paste
			// instead of dropping it together with its children. Nothing is written into it,
			// so an empty one is not forked either.
			p.mode.removeSelection = false
			p.pasteAbove = true
		}
		// The focused block is either gone by the end of Exec — dropped by removeSelection,
		// or forked to a fresh id and unlinked — or it no longer holds the end of the paste,
		// which is where the caret goes. A position inside it would put the caret in the
		// wrong block or at a dead id: Android takes any caretPosition >= 0 in preference to
		// blockIds. intoBlock reports the caret through blockIds the same way.
		p.caretPos = -1
	}
	return
}

// rehomeFirstPasteChildren keeps the subtree of the first pasted block alive when the block
// itself is dropped in favour of the reused focused block. State.Unlink only removes an id
// from its parent's ChildrenIds: the subtree stays in the paste state but stops being
// reachable from its root, so insertUnderSelection, which walks the tree, never moves it into
// the document and the nested content is silently lost.
//
// Re-attaching the children to the paste root in the place their parent held is enough on its
// own: they then land in the document as blocks following the reused one. When the reused
// block's style can own children they are re-parented onto it afterwards, once
// insertUnderSelection has put them in the document — see adoptPastedChildren.
func (p *pasteCtrl) rehomeFirstPasteChildren(selText, firstPasteText text.Block) error {
	childIds := append([]string(nil), firstPasteText.Model().ChildrenIds...)
	if len(childIds) == 0 {
		return nil
	}
	for _, id := range childIds {
		p.ps.Unlink(id)
	}
	if err := p.ps.InsertTo(firstPasteText.Model().Id, model.Block_Bottom, childIds...); err != nil {
		return fmt.Errorf("re-attach children of the first pasted block: %w", err)
	}
	// A header block never takes them, whatever its style: header blocks are told apart by
	// id, and hiding the description unlinks it, which would take its children with it.
	if text.CanHaveChildren(selText.Model().GetText().GetStyle()) && !state.IsRequiredBlockId(selText.Model().Id) {
		p.adoptedChildIds = childIds
		p.adoptParentId = selText.Model().Id
	}
	return nil
}

// adoptPastedChildren re-parents the children of the dropped first pasted block onto the
// focused block that took its place, which insertUnderSelection has just left as their
// preceding sibling. A style that cannot own children keeps them there instead.
//
// They go in front of the children the focused block already had, which GO-7513 keeps alive:
// the caret sat in its text, above everything nested under it, and pasted content belongs
// where the caret was. This also keeps the pasted subtree contiguous.
func (p *pasteCtrl) adoptPastedChildren() error {
	if len(p.adoptedChildIds) == 0 {
		return nil
	}
	for _, id := range p.adoptedChildIds {
		p.s.Unlink(id)
	}
	if err := p.s.InsertTo(p.adoptParentId, model.Block_InnerFirst, p.adoptedChildIds...); err != nil {
		return fmt.Errorf("re-parent pasted children onto the reused block: %w", err)
	}
	return nil
}

// isDisposablePlaceholder reports whether a focused text block holds nothing a user put
// there, so that paste can drop it instead of reusing it for the first pasted line.
//
// text.Block.IsEmpty covers the text itself plus marks, style, checked state, both colors,
// both icon fields and both alignments. Three things it does not cover matter just as much
// here: children, because unlinking a block orphans its whole subtree and the state apply
// then deletes it; Fields, which carries a code block's language and survives a style change
// back to Paragraph; and Restrictions, because dropping the block instead of writing to it
// would slip past the restriction check that a write would have failed.
func isDisposablePlaceholder(b text.Block) bool {
	m := b.Model()
	return b.IsEmpty() &&
		len(m.ChildrenIds) == 0 &&
		len(m.Fields.GetFields()) == 0 &&
		!hasRestrictions(m.Restrictions)
}

func hasRestrictions(r *model.BlockRestrictions) bool {
	return r != nil && (r.Read || r.Edit || r.Remove || r.Drag || r.DropOn)
}

// intoBlock handles pasting a single text block into the focused block inline.
// It calls RangeTextPaste to insert the paste text at the selection range within the
// existing block, then unlinks the paste text from the paste state.
// When intoBlockCopyStyle is true and the paste replaces all text (or fills an empty
// Paragraph block), the target block's style is overwritten with the paste block's style.
func (p *pasteCtrl) intoBlock() (err error) {
	var (
		firstSelText   = p.getFirstSelectedText()
		firstPasteText = p.getFirstPasteText()
	)
	if firstSelText == nil || firstPasteText == nil {
		return
	}
	wasEmpty := firstSelText.GetText() == "" && !state.IsRequiredBlockId(firstSelText.Model().Id)
	p.caretPos, err = firstSelText.RangeTextPaste(p.selRange.From, p.selRange.To, firstPasteText.Model(), p.mode.intoBlockCopyStyle)
	p.ps.Unlink(firstPasteText.Model().Id)
	if err == nil && wasEmpty {
		// an empty block's id is shared with peers — fork it. The caret is
		// reported through blockIds instead of a position in the (replaced)
		// focused block.
		p.filledEmptyBlockId = firstSelText.Model().Id
		p.caretPos = -1
	}
	return
}

// multiRange handles pasting when multiple blocks are selected. It merges the first paste
// text into the first selected block (if styles match), and the last paste text into the
// last selected block (if styles match). The middle selected blocks are marked for removal
// via removeSelection, and the paste blocks replace them via insertUnderSelection.
func (p *pasteCtrl) multiRange() (err error) {
	var (
		firstSelText   = p.getFirstSelectedText()
		firstPasteText = p.getFirstPasteText()
		lastSelText    = p.getLastSelectedText()
		lastPasteText  = p.getLastPasteText()
	)
	if firstSelText != nil && firstSelText.GetText() != "" {
		if _, err = firstSelText.RangeSplit(p.selRange.From, p.selRange.From, false); err != nil {
			return
		}
		if firstPasteText != nil && firstPasteText.Model().GetText().Style == firstSelText.Model().GetText().Style {
			if err = firstSelText.Merge(firstPasteText); err != nil {
				return
			}
			p.ps.Unlink(firstPasteText.Model().Id)
		}
		p.selIds = p.selIds[1:]
	}
	if lastSelText != nil && p.selRange.To > 0 && p.selRange.To < int32(textutil.UTF16RuneCountString(lastSelText.GetText())) {
		if _, err = lastSelText.RangeSplit(p.selRange.To, p.selRange.To, true); err != nil {
			return
		}
		if lastPasteText != nil && lastPasteText.Model().GetText().Style == lastSelText.Model().GetText().Style {
			if err = lastPasteText.Merge(lastSelText); err != nil {
				return
			}
		} else {
			p.selIds = p.selIds[0 : len(p.selIds)-1]
		}
	}
	return
}

// insertUnderSelection moves all remaining blocks from the paste state into the document.
// Non-root paste blocks are added to the doc state and their IDs collected in blockIds.
// The paste root's children are inserted right after the first selected block (Block_Bottom),
// or right before it when singleRange keeps that block below the paste (Block_Top).
func (p *pasteCtrl) insertUnderSelection() (err error) {
	var (
		targetId  string
		targetPos model.BlockPosition
	)
	if len(p.selIds) > 0 {
		targetId = p.selIds[0]
		if state.IsRequiredBlockId(targetId) {
			targetId = template.HeaderLayoutId
		}
		targetPos = model.Block_Bottom
		if p.pasteAbove {
			targetPos = model.Block_Top
		}
	}

	return p.ps.Iterate(func(b simple.Block) (isContinue bool) {
		if b.Model().Id != p.ps.RootId() {
			p.s.Add(b)
			p.blockIds = append(p.blockIds, b.Model().Id)
		} else {
			p.s.InsertTo(targetId, targetPos, b.Model().ChildrenIds...)
		}
		return true
	})
}

func (p *pasteCtrl) removeSelection() {
	for _, toRemove := range p.selIds {
		if !state.IsRequiredBlockId(toRemove) {
			p.s.Unlink(toRemove)
		}
	}
}

func (p *pasteCtrl) processFiles() (err error) {
	p.ps.Iterate(func(b simple.Block) (isContinue bool) {
		if file := b.Model().GetFile(); file != nil && file.State == model.BlockContentFile_Empty {
			if strings.HasPrefix(file.Name, base64ImagePrefix) {
				err = p.handleBase64(b, file)
				if err != nil {
					log.Errorf("error handling base64 image: %v", err)
				}
			} else if file.Name != "" {
				p.uploadArr = append(p.uploadArr, pb.RpcBlockUploadRequest{
					ContextId: p.s.RootId(),
					BlockId:   b.Model().Id,
					Url:       file.Name,
				})
			}
		}
		return true
	})
	return
}

func (p *pasteCtrl) handleBase64(b simple.Block, file *model.BlockContentFile) error {
	index := strings.Index(file.Name, base64Prefix)
	if index > 0 {
		file.Name = file.Name[index+len(base64Prefix):]
		fileContent, err := base64.StdEncoding.DecodeString(file.Name)
		if err != nil {
			return err
		}
		file.Name = "image"
		p.uploadArr = append(p.uploadArr, pb.RpcBlockUploadRequest{
			ContextId: p.s.RootId(),
			BlockId:   b.Model().Id,
			Bytes:     fileContent,
		})
		return nil
	}
	return errors.New("invalid base64 image")
}

// normalize adjusts paste block styles that are only valid for specific system blocks:
// Title style is converted to Header1, Description style is converted to Paragraph.
// The original title/description blocks are exempt from conversion.
func (p *pasteCtrl) normalize() {
	p.ps.Iterate(func(b simple.Block) (isContinue bool) {
		if txtBlock := b.Model().GetText(); txtBlock != nil {
			if txtBlock.Style == model.BlockContentText_Title && b.Model().Id != template.TitleBlockId {
				txtBlock.Style = model.BlockContentText_Header1
			} else if txtBlock.Style == model.BlockContentText_Description && b.Model().Id != template.DescriptionBlockId {
				txtBlock.Style = model.BlockContentText_Paragraph
			}
		}
		return true
	})
}

// intoTableCell handles pasting into a table cell. A cell holds exactly one text block, so
// the pasted content is flattened into a single line-joined string — but unlike a code
// block, a cell supports inline marks and a text color, so text keeps its formatting instead
// of having it dropped (anytype-ts#2321). Anything else keeps pasting from the text slot; see
// cellPasteContent.
func (p *pasteCtrl) intoTableCell() (err error) {
	selText := p.getFirstSelectedText()
	if selText == nil {
		return
	}

	tb := p.cellPasteContent(selText.Model())
	if tb.GetText().Text == "" && p.mode.textBuf != "" {
		tb.GetText().Text = p.mode.textBuf
	}
	// Strip trailing newlines when the selection reaches the end of the cell, because
	// there is no text after the selection to absorb them. This prevents clipboard
	// artifacts (trailing \n or \r\n) from adding blank lines.
	textLen := int32(textutil.UTF16RuneCountString(selText.GetText()))
	if p.selRange.To >= textLen {
		tb.GetText().Text = strings.TrimRight(tb.GetText().Text, "\n\r")
	}
	p.ps.Get(p.ps.RootId()).Model().ChildrenIds = nil
	p.caretPos, err = selText.RangeTextPaste(p.selRange.From, p.selRange.To, tb, true)
	if err != nil {
		return fmt.Errorf("paste into table cell: %w", err)
	}
	return nil
}

// cellPasteContent decides what the paste is flattened into before it lands in a cell.
//
// The block returned here carries the background and text color of the cell being pasted
// into, not those of whatever was copied. Both belong to the cell — a fill is what makes a
// header row look like a header, and a row or column can be colored as a whole — while a copy
// carries its source block's colors like any other block. RangeTextPaste adopts the pasted
// block's colors unconditionally when it fills an empty cell or replaces all of its text, so
// naming the cell's own makes that assignment a no-op: pasting never repaints a cell, never
// blanks the grey of a header cell, and never clears a column's text color. The copied text
// colors still arrive, as marks over their own lines; see flattenForCell.
//
// Paragraph text flattens losslessly: a cell is a paragraph text block itself, so the marks
// and colors of what was copied transfer straight onto it (anytype-ts#2321). No other shape does.
// A Code or Toggle block, a heading, or a nested block's indentation, only fits in a cell as
// text, and the markdown text slot renders that structure while a raw line join throws it
// away — so anything but plain paragraph text keeps pasting from the text slot, as it did
// before cells got a mode of their own.
func (p *pasteCtrl) cellPasteContent(cell *model.Block) *model.Block {
	if !p.pastesParagraphTextOnly() && p.mode.textBuf != "" {
		return &model.Block{
			Content: &model.BlockContentOfText{
				Text: &model.BlockContentText{
					Text:  p.mode.textBuf,
					Color: cell.GetText().GetColor(),
					Marks: &model.BlockContentTextMarks{},
				},
			},
			BackgroundColor: cell.GetBackgroundColor(),
		}
	}
	return p.flattenForCell(cell)
}

// pastesParagraphTextOnly reports whether the paste is made up entirely of paragraph text
// blocks, which is the one shape a cell can take over without losing anything. Non-text
// blocks have no place in a cell at all, any other text style carries meaning a plain
// paragraph cannot express, and a block owning children carries nesting that a line join
// flattens away.
func (p *pasteCtrl) pastesParagraphTextOnly() bool {
	var (
		textCount    int
		nonTextCount int
		nonParagraph bool
		nested       bool
	)
	_ = p.ps.Iterate(func(b simple.Block) (isContinue bool) {
		if b.Model().Id == p.ps.RootId() {
			return true
		}
		if len(b.Model().GetChildrenIds()) > 0 {
			nested = true
		}
		tb, ok := b.(text.Block)
		if !ok {
			nonTextCount++
			return true
		}
		textCount++
		if tb.Model().GetText().GetStyle() != model.BlockContentText_Paragraph {
			nonParagraph = true
		}
		return true
	})
	return textCount > 0 && nonTextCount == 0 && !nonParagraph && !nested
}

// flattenForCell joins every pasted text block into one line-separated string and shifts
// each block's marks to their new positions, so that pasting into a table cell keeps the
// inline formatting (bold, links, ...) and each block's text color. A cell can hold only a
// single text block, which is why the content is flattened at all.
//
// A copied block's own text color becomes TextColor marks over its line. The cell has a
// single block color for all its lines, so carrying the first block's there would paint every
// line with it and lose the color of the others. The block colors come from the cell itself
// (see cellPasteContent).
func (p *pasteCtrl) flattenForCell(cell *model.Block) *model.Block {
	var (
		bld    strings.Builder
		marks  []*model.BlockContentTextMark
		offset int32
		first  = true
	)
	p.ps.Iterate(func(b simple.Block) (isContinue bool) {
		tb, ok := b.(text.Block)
		if !ok {
			return true
		}
		txt := tb.Model().GetText()
		if txt == nil {
			return true
		}
		if !first {
			bld.WriteString("\n")
			offset++
		}
		first = false
		for _, m := range txt.GetMarks().GetMarks() {
			if m.GetRange() == nil {
				continue
			}
			marks = append(marks, &model.BlockContentTextMark{
				Range: &model.Range{
					From: m.Range.From + offset,
					To:   m.Range.To + offset,
				},
				Type:  m.Type,
				Param: m.Param,
			})
		}
		lineLen := int32(textutil.UTF16RuneCountString(txt.Text))
		marks = append(marks, lineColorMarks(txt, offset, lineLen)...)
		bld.WriteString(txt.Text)
		offset += lineLen
		return true
	})
	return &model.Block{
		Content: &model.BlockContentOfText{
			Text: &model.BlockContentText{
				Text:  bld.String(),
				Style: model.BlockContentText_Paragraph,
				Color: cell.GetText().GetColor(),
				Marks: &model.BlockContentTextMarks{Marks: marks},
			},
		},
		BackgroundColor: cell.GetBackgroundColor(),
	}
}

// lineColorMarks turns a copied block's own text color into TextColor marks over its line,
// which starts at offset in the flattened text. Spans that an inline TextColor mark already
// colors are left out: the inline color is the one shown there, and a block-wide mark over it
// would put two colors on the same text.
func lineColorMarks(txt *model.BlockContentText, offset, lineLen int32) []*model.BlockContentTextMark {
	if txt.GetColor() == "" || lineLen == 0 {
		return nil
	}
	var inline []*model.Range
	for _, m := range txt.GetMarks().GetMarks() {
		if m.GetType() == model.BlockContentTextMark_TextColor && m.GetRange() != nil {
			inline = append(inline, m.Range)
		}
	}
	sort.Slice(inline, func(i, j int) bool { return inline[i].From < inline[j].From })

	var (
		marks []*model.BlockContentTextMark
		pos   int32
	)
	colorUpTo := func(to int32) {
		to = min(to, lineLen)
		if pos < to {
			marks = append(marks, &model.BlockContentTextMark{
				Range: &model.Range{From: pos + offset, To: to + offset},
				Type:  model.BlockContentTextMark_TextColor,
				Param: txt.GetColor(),
			})
		}
	}
	for _, r := range inline {
		colorUpTo(r.From)
		pos = max(pos, r.To)
	}
	colorUpTo(lineLen)
	return marks
}

// intoCodeBlock handles pasting into a Code block. All paste text blocks are joined with
// newlines into a single string (or the TextSlot buffer is used directly), then inserted via
// RangeTextPaste with style copying enabled. The paste state children are cleared so
// insertUnderSelection does not duplicate them.
func (p *pasteCtrl) intoCodeBlock() (err error) {
	selText := p.getFirstSelectedText()
	var txt = p.mode.textBuf
	if txt == "" {
		var txtArr []string
		p.ps.Iterate(func(b simple.Block) (isContinue bool) {
			if tb, ok := b.(text.Block); ok {
				txtArr = append(txtArr, tb.GetText())
			}
			return true
		})
		txt = strings.Join(txtArr, "\n")
	}
	// Strip trailing newlines when selection reaches the end of the code block,
	// because there is no text after the selection to absorb them. This prevents
	// clipboard artifacts (trailing \n or \r\n) from adding blank lines.
	textLen := int32(textutil.UTF16RuneCountString(selText.GetText()))
	if p.selRange.To >= textLen {
		txt = strings.TrimRight(txt, "\n\r")
	}
	tb := &model.Block{
		Content: &model.BlockContentOfText{
			Text: &model.BlockContentText{
				Text:  txt,
				Marks: &model.BlockContentTextMarks{},
			},
		},
	}
	p.ps.Get(p.ps.RootId()).Model().ChildrenIds = nil
	p.caretPos, err = selText.RangeTextPaste(p.selRange.From, p.selRange.To, tb, true)
	return err
}
