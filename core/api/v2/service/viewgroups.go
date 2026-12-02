package v2service

// viewgroups.go makes a kanban's column order writable: `groups` in the set
// channel of insert_view and update_view.
//
// The app orders a board's columns by the dataview's group order for that
// view (groupOrders: group id, index, hidden, background color), which the
// AnyBlock form carries as the view's `groups` array in display order. For a
// board grouped by a select property a group id is the option's object id,
// and the column of objects with no value is the group "empty". Without a
// stored order the columns come in the kanban core's order — the no-value
// column, then the options in option order (relationutils.CompareOptionOrder)
// — so a board needs `groups` only for an order other than the options' own.
//
// The caller speaks option NAMES, the vocabulary every other value channel
// uses; the view document holds ids. Names are resolved here, into the edited
// view's JSON, and the dataview re-import turns that array into the group
// order (commitDataviewBlock). The views read translates back
// (nameViewGroups), so a read view's groups can be sent as they are.

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	v2model "github.com/anyproto/anytype-heart/core/api/v2/model"
	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/pkg/lib/anyblockjson"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
)

// noValueGroupId is the group id of a board's no-value column (the kanban
// service's "empty" group).
const noValueGroupId = "empty"

// plannedGroupIdPrefix marks the column id a dry run gives an option the
// batch would create: no option id or group id has it.
const plannedGroupIdPrefix = "planned:"

// maxV2ViewGroups bounds one groups array — the maxItems the served schema
// advertises (M6: advertised = enforced). A board has one column per option
// plus the no-value column.
const maxV2ViewGroups = 512

// v2ViewGroupColors is the palette a column's background_color takes — the
// option and icon palette (v2IconColorProp).
var v2ViewGroupColors = []string{"grey", "yellow", "orange", "red", "pink", "purple", "blue", "ice", "teal", "lime"}

// v2ViewGroupEntryFields is the object form of one groups entry.
var v2ViewGroupEntryFields = []string{"name", "id", "hidden", "background_color"}

// viewGroupEntry is one decoded entry of an authored groups array.
type viewGroupEntry struct {
	path    string
	noValue bool
	term    string // an option name or id, as sent
	// byId marks the object form's id member: a term copied from the object
	// document rather than written by hand
	byId bool
	// byName marks the object form's name member: resolved through the
	// option names only, never as an id or the no-value column
	byName bool
	// hidden and color are set only when the entry's object form names them;
	// a nil keeps what the stored order says for that column
	hidden *bool
	color  *string
}

// viewGroupState is one column of a view's stored group order.
type viewGroupState struct {
	hidden bool
	color  string
}

// groupBySelect resolves a view's group_by (the document spelling the view
// JSON holds) to its stored key and format. ok is false when nothing answers
// to the spelling.
func (a *v2StateApplier) groupBySelect(groupBy string) (storedKey string, format model.RelationFormat, ok bool) {
	storedKey = groupBy
	if keys := a.marshalOptions().Keys; keys != nil {
		if key, _ := keys.PropertyKey(groupBy); key != "" {
			storedKey = key
		}
	}
	if rel, err := bundle.GetRelation(domain.RelationKey(storedKey)); err == nil {
		return storedKey, rel.Format, true
	}
	if a.resolvers != nil {
		if format, ok := a.resolvers.ResolveFormat(domain.RelationKey(storedKey)); ok {
			return storedKey, format, true
		}
	}
	return storedKey, 0, false
}

// storedViewGroups reads the view JSON's current group order: column id →
// state, and the ids in order.
func storedViewGroups(view map[string]any) (map[string]viewGroupState, []string) {
	raw, _ := view["groups"].([]any)
	states := make(map[string]viewGroupState, len(raw))
	order := make([]string, 0, len(raw))
	for _, item := range raw {
		group, _ := item.(map[string]any)
		id, _ := group["id"].(string)
		if id == "" {
			continue
		}
		hidden, _ := group["hidden"].(bool)
		color, _ := group["background_color"].(string)
		if _, seen := states[id]; !seen {
			order = append(order, id)
		}
		states[id] = viewGroupState{hidden: hidden, color: color}
	}
	return states, order
}

// viewGroupsJSON renders resolved columns in the view document's form.
func viewGroupsJSON(ids []string, states map[string]viewGroupState) []any {
	out := make([]any, 0, len(ids))
	for _, id := range ids {
		group := map[string]any{"id": id}
		if state := states[id]; state.hidden {
			group["hidden"] = true
		}
		if state := states[id]; state.color != "" {
			group["background_color"] = state.color
		}
		out = append(out, group)
	}
	return out
}

// decodeViewGroups validates the shape of an authored groups array. Shape
// failures append issues; the entries come back only when the whole array
// decoded.
func decodeViewGroups(raw json.RawMessage, path string, issues *[]v2model.Issue) ([]viewGroupEntry, bool) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		*issues = append(*issues, v2model.Issue{Path: path,
			Message: "groups takes an array of the board's columns: option names of group_by, null for the no-value column, or {name, hidden, background_color}"})
		return nil, false
	}
	if len(items) > maxV2ViewGroups {
		*issues = append(*issues, v2model.Issue{Path: path,
			Message: fmt.Sprintf("%d columns; the cap is %d (the advertised maxItems)", len(items), maxV2ViewGroups)})
		return nil, false
	}
	entries := make([]viewGroupEntry, 0, len(items))
	ok := true
	for i, item := range items {
		entry := viewGroupEntry{path: fmt.Sprintf("%s[%d]", path, i)}
		bad := func(msg string) {
			*issues = append(*issues, v2model.Issue{Path: entry.path, Message: msg})
			ok = false
		}
		if isJSONNull(item) {
			entry.noValue = true
			entries = append(entries, entry)
			continue
		}
		var name string
		if err := json.Unmarshal(item, &name); err == nil {
			entry.term = name
			entry.noValue = name == ""
			entries = append(entries, entry)
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(item, &fields); err != nil {
			bad("a column is an option name, null for the no-value column, or an object {name, hidden, background_color}")
			continue
		}
		entryOk := true
		for _, field := range sortedKeys(fields) {
			if !slices.Contains(v2ViewGroupEntryFields, field) {
				bad(fmt.Sprintf("unknown column field %q (allowed: %s)", field, strings.Join(v2ViewGroupEntryFields, ", ")))
				entryOk = false
			}
		}
		rawName, hasName := fields["name"]
		rawId, hasId := fields["id"]
		switch {
		case hasName && hasId:
			bad("give the column's name or its id, not both")
			entryOk = false
		case hasName:
			if isJSONNull(rawName) {
				entry.noValue = true
			} else if err := json.Unmarshal(rawName, &entry.term); err != nil {
				bad("name takes an option name, or null for the no-value column")
				entryOk = false
			} else {
				entry.noValue = entry.term == ""
				entry.byName = true
			}
		case hasId:
			entry.byId = true
			if err := json.Unmarshal(rawId, &entry.term); err != nil || entry.term == "" {
				bad("id takes an option id")
				entryOk = false
			}
		default:
			bad("name the column: {\"name\": \"<option name>\"}, or name null for the no-value column")
			entryOk = false
		}
		if rawHidden, has := fields["hidden"]; has {
			hidden := false
			if !isJSONNull(rawHidden) {
				if err := json.Unmarshal(rawHidden, &hidden); err != nil {
					bad("hidden takes a boolean")
					entryOk = false
				}
			}
			entry.hidden = &hidden
		}
		if rawColor, has := fields["background_color"]; has {
			color := ""
			if !isJSONNull(rawColor) {
				refusal := "background_color takes one of: " + strings.Join(v2ViewGroupColors, ", ") + " (null clears it)"
				switch err := json.Unmarshal(rawColor, &color); {
				case err != nil:
					bad(refusal)
					entryOk = false
				case !slices.Contains(v2ViewGroupColors, color):
					*issues = append(*issues, enumIssue(entry.path+".background_color", color, "a color", v2ViewGroupColors,
						v2model.Issue{Path: entry.path, Message: refusal}))
					ok, entryOk = false, false
				}
			}
			entry.color = &color
		}
		if entryOk {
			entries = append(entries, entry)
		}
	}
	return entries, ok
}

// applyViewGroups resolves an authored groups array against the view as the
// op leaves it (group_by may be set by the same op) and writes the column
// order into the view JSON. Columns the array leaves out keep a place: the
// no-value column first, where the app puts it, and the options after the
// named ones in option order — the app sorts a column with no stored index
// unpredictably, so every column gets one.
func (a *v2StateApplier) applyViewGroups(raw json.RawMessage, set map[string]json.RawMessage, view map[string]any, path string, issues *[]v2model.Issue) error {
	entries, ok := decodeViewGroups(raw, path, issues)
	if !ok {
		return nil
	}
	groupBy, _ := view["group_by"].(string)
	if groupBy == "" {
		*issues = append(*issues, v2model.Issue{Path: path,
			Message: "groups orders the columns a kanban view takes from group_by, and this view groups by nothing",
			Hint:    `set group_by to a select property in the same set, e.g. {"type":"kanban","group_by":"status","groups":["Planned","Doing","Done"]}`})
		return nil
	}
	storedKey, format, known := a.groupBySelect(groupBy)
	if !known {
		if !setNames(set, "group_by") {
			*issues = append(*issues, v2model.Issue{Path: path,
				Message: fmt.Sprintf("the view groups by %q, which no property answers to; set group_by to a select property", groupBy)})
		}
		// an authored group_by that resolves to nothing is refused by name
		// with the did-you-mean (validateViewKeys)
		return nil
	}
	if format != model.RelationFormat_status {
		*issues = append(*issues, v2model.Issue{Path: path,
			Message: fmt.Sprintf("groups is supported for a board grouped by a select property; %q is %s, whose columns keep the app's order",
				groupBy, anyblockjson.FormatName(format)),
			Hint: "drop groups, or group by a select property"})
		return nil
	}
	options, err := a.s.optionsInOptionOrder(a.spaceId, storedKey)
	if err != nil {
		return err
	}
	if a.resolvers != nil {
		// the options this request created, which the index may not list yet
		for _, created := range a.resolvers.createdOptionsOf(storedKey) {
			if !slices.ContainsFunc(options, func(o *model.RelationOption) bool { return o.Id == created.Id }) {
				options = append(options, created)
			}
		}
	}
	byName := map[string][]string{}
	isOption := map[string]bool{}
	var names []string
	for _, option := range options {
		if _, seen := byName[option.Text]; !seen {
			names = append(names, option.Text)
		}
		byName[option.Text] = append(byName[option.Text], option.Id)
		isOption[option.Id] = true
	}
	if a.resolvers != nil {
		// a dry run's options for this property, named in a refusal's hint
		// like the ones that exist
		for _, name := range a.resolvers.plannedOptionNames(storedKey) {
			if _, exists := byName[name]; !exists && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
	}
	stored, _ := storedViewGroups(view)
	states := make(map[string]viewGroupState, len(options)+1)
	for id, state := range stored {
		states[id] = state
	}
	placed := map[string]bool{}
	var named []string
	valid := true
	for _, entry := range entries {
		id, refused := a.resolveGroupTerm(entry, byName, isOption, storedKey, groupBy, names, issues)
		if refused {
			valid = false
		}
		if id == "" {
			continue
		}
		if placed[id] {
			*issues = append(*issues, v2model.Issue{Path: entry.path,
				Message: fmt.Sprintf("names a column an earlier entry already placed (%s)", describeGroupTerm(entry))})
			valid = false
			continue
		}
		placed[id] = true
		state := states[id]
		if entry.hidden != nil {
			state.hidden = *entry.hidden
		}
		if entry.color != nil {
			state.color = *entry.color
		}
		states[id] = state
		named = append(named, id)
	}
	if !valid {
		return nil
	}
	ordered := make([]string, 0, len(options)+1)
	if !placed[noValueGroupId] {
		ordered = append(ordered, noValueGroupId)
	}
	ordered = append(ordered, named...)
	for _, option := range options {
		if !placed[option.Id] {
			ordered = append(ordered, option.Id)
		}
	}
	view["groups"] = viewGroupsJSON(ordered, states)
	if viewType, _ := view["type"].(string); viewType != "kanban" {
		shown := viewType
		if shown == "" {
			shown = "table"
		}
		a.warnings = append(a.warnings, v2model.Issue{Path: path,
			Message: fmt.Sprintf("the column order is stored, but this view is a %s: it shows as columns once the view's type is kanban", shown)})
	}
	return nil
}

// resolveGroupTerm resolves one authored column to its group id. An empty id
// places nothing: the entry was refused (refused, with its issue appended)
// or left out with a warning.
func (a *v2StateApplier) resolveGroupTerm(entry viewGroupEntry, byName map[string][]string, isOption map[string]bool,
	storedKey, groupBy string, names []string, issues *[]v2model.Issue) (id string, refused bool) {
	switch {
	case entry.noValue:
		return noValueGroupId, false
	case entry.byId:
		// an explicit id is an id, never looked up as a name: {"id":"empty"}
		// is the no-value column even beside an option named "empty"
		if isOption[entry.term] || entry.term == noValueGroupId {
			return entry.term, false
		}
		// an id copied from the object document whose option is gone: the
		// column shows nowhere, so it is left out rather than refused, and a
		// read sent back does not fail on a deleted option
		a.warnings = append(a.warnings, v2model.Issue{Path: entry.path,
			Message: fmt.Sprintf("%q is no option of %q (deleted?), so it has no column and is left out", entry.term, groupBy)})
		return "", false
	case len(byName[entry.term]) == 1:
		return byName[entry.term][0], false
	case len(byName[entry.term]) > 1:
		// two options share the name (made elsewhere: this API refuses a
		// duplicate), and a name cannot say which column is meant
		*issues = append(*issues, v2model.Issue{Path: entry.path,
			Message: fmt.Sprintf("%q names %d options of %q: %s", entry.term, len(byName[entry.term]), groupBy,
				joinCapped(byName[entry.term])),
			Hint: `name the column by its option id: {"id": "<one of those ids>"}`})
		return "", true
	case a.pendingDryRunOption(storedKey, entry.term):
		// a dry run's option an earlier op of this batch would create:
		// accepted as the real run accepts it, under an id of its own (a
		// planned option named "empty" is not the no-value column); nothing
		// here is committed
		return plannedGroupIdPrefix + entry.term, false
	case !entry.byName && (isOption[entry.term] || entry.term == noValueGroupId):
		return entry.term, false // an id, as the document spells it
	}
	*issues = append(*issues, unknownGroupIssue(entry, groupBy, names))
	return "", true
}

// pendingDryRunOption reports a name a dry run of this batch would create as
// an option of the property — so a dry run agrees with the real run, where
// the option exists by the time the view op resolves it.
func (a *v2StateApplier) pendingDryRunOption(storedKey, name string) bool {
	return a.resolvers != nil && a.resolvers.dryRun && a.resolvers.dryReported[optionRef{property: storedKey, name: name}]
}

func describeGroupTerm(entry viewGroupEntry) string {
	if entry.noValue {
		return "the no-value column"
	}
	return fmt.Sprintf("%q", entry.term)
}

// unknownGroupIssue refuses a column name the property does not have, with
// the did-you-mean and the property's options in option order.
func unknownGroupIssue(entry viewGroupEntry, groupBy string, names []string) v2model.Issue {
	listed := make([]string, 0, len(names))
	for _, name := range names {
		listed = append(listed, fmt.Sprintf("%q", name))
	}
	options := "it has no options yet"
	if len(listed) > 0 {
		options = "its options: " + joinCapped(listed)
	}
	fallback := v2model.Plain(options + "; null names the no-value column")
	return v2model.Issue{
		Path:    entry.path,
		Message: fmt.Sprintf("%q is not an option of %q", entry.term, groupBy),
	}.WithHint(didYouMean(entry.term, names, fallback))
}

// settleViewGroups is the groups step both view ops end their merge with:
// an authored groups array is resolved; otherwise a group_by the op changed
// leaves the stored order naming another property's columns, so it is
// dropped. Nothing writes an order the op did not author: with none stored,
// the kanban core shows a select board's columns in option order
// (core/kanban GroupStatus), and that order keeps tracking the options —
// one added later takes its place — where a written default would freeze
// the columns as they were when the view was made. groupByBefore is the
// view's group_by before the op's merge.
func (a *v2StateApplier) settleViewGroups(set map[string]json.RawMessage, view map[string]any, groupByBefore, opPath string, issues *[]v2model.Issue) error {
	if raw, authored := set["groups"]; authored {
		if isJSONNull(raw) {
			return nil // cleared by the merge: the core's option order applies
		}
		return a.applyViewGroups(raw, set, view, opPath+".set.groups", issues)
	}
	if groupBy, _ := view["group_by"].(string); setNames(set, "group_by") && groupBy != groupByBefore {
		delete(view, "groups")
	}
	return nil
}

// nameViewGroups translates the views read's groups from the document's
// option ids to the names a write takes, for boards grouped by a select
// property: an option name, null for the no-value column, and the object
// form {name, hidden, background_color} when either is set. A column whose
// option no longer exists is dropped (it shows nowhere), and a column whose
// name another option shares is served as {id, hidden, background_color},
// the form a write resolves exactly. Boards grouped otherwise keep their raw
// ids.
func (s *Service) nameViewGroups(spaceId string, dv *model.BlockContentDataview, views []json.RawMessage) ([]json.RawMessage, error) {
	groupKeys := make(map[string]string, len(dv.GetViews()))
	for _, view := range dv.GetViews() {
		if view != nil && view.GroupRelationKey != "" {
			groupKeys[view.Id] = view.GroupRelationKey
		}
	}
	if len(groupKeys) == 0 {
		return views, nil
	}
	formatOf := storeFormatResolver(s, spaceId)
	out := make([]json.RawMessage, len(views))
	for i, raw := range views {
		out[i] = raw
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, fmt.Errorf("decode view: %w", err)
		}
		rawGroups, hasGroups := fields["groups"]
		if !hasGroups {
			continue
		}
		var id string
		if err := json.Unmarshal(fields["id"], &id); err != nil {
			continue
		}
		key := groupKeys[id]
		if key == "" {
			continue
		}
		if format, ok := formatOf(domain.RelationKey(key)); !ok || format != model.RelationFormat_status {
			continue
		}
		var groups []struct {
			Id              string `json:"id"`
			Hidden          bool   `json:"hidden"`
			BackgroundColor string `json:"background_color"`
		}
		if err := json.Unmarshal(rawGroups, &groups); err != nil {
			continue // not the document's shape: served as it is
		}
		options, err := s.optionsInOptionOrder(spaceId, key)
		if err != nil {
			return nil, err
		}
		nameOf := make(map[string]string, len(options))
		shared := map[string]int{}
		for _, option := range options {
			nameOf[option.Id] = option.Text
			shared[option.Text]++
		}
		named := make([]any, 0, len(groups))
		listed := map[string]bool{}
		noValueListed := false
		for _, group := range groups {
			var name any
			switch name0, isOption := nameOf[group.Id]; {
			case group.Id == noValueGroupId:
				if noValueListed {
					continue
				}
				noValueListed = true
			case isOption && shared[name0] > 1:
				// a name two options share cannot address either column, so
				// each is served by its id, which a write takes back exactly
				entry := map[string]any{"id": group.Id}
				if group.Hidden {
					entry["hidden"] = true
				}
				if group.BackgroundColor != "" {
					entry["background_color"] = group.BackgroundColor
				}
				named = append(named, entry)
				continue
			case isOption:
				if listed[name0] {
					continue
				}
				listed[name0] = true
				name = name0
			default:
				continue
			}
			if !group.Hidden && group.BackgroundColor == "" {
				named = append(named, name)
				continue
			}
			entry := map[string]any{"name": name}
			if group.Hidden {
				entry["hidden"] = true
			}
			if group.BackgroundColor != "" {
				entry["background_color"] = group.BackgroundColor
			}
			named = append(named, entry)
		}
		if fields["groups"], err = json.Marshal(named); err != nil {
			return nil, fmt.Errorf("encode view groups: %w", err)
		}
		if out[i], err = json.Marshal(fields); err != nil {
			return nil, fmt.Errorf("encode view: %w", err)
		}
	}
	return out, nil
}
