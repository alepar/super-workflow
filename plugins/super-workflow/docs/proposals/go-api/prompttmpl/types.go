// Package prompttmpl checks and renders Markdown prompt templates. It works
// with a caller-supplied source set and schema and does not read files.
//
// Parse reads root-relative .tmpl.md sources. Set.Check resolves one source
// and optional section against the declared input schema. Program.Render
// evaluates that checked program and returns text interleaved with engine
// slots for the caller to fill.
//
// A template uses {{name}} to interpolate a declared input and {{name.field}}
// to select a JSON field. Names are case-sensitive ASCII identifiers: letters
// or underscores first, followed by letters, digits, underscores or hyphens.
// #if tests a flag, nonempty list or enum membership; #if present checks for
// an optional value before another operation can use it. #match selects an
// enum, @model or @class arm. #each binds a list item and a one-based @n.
// #section declares a selectable part, and {{> file#section alias=input}}
// includes part or all of another source against the same input environment.
//
// #shared marks a part of the entry that is the same for every unit of a
// step: definition text a caller may deliver apart from the rest, for
// example as a system prompt its sibling units share. Text supplied by a run
// has no such standing, so a shared part takes it only as data: an untrusted
// or author text on its own line, or @json, which Program.RenderShared
// returns apart from the text around it. Inline it takes an enum or a
// commit; of the engine slots, only @contract.
//
// Text kinds control placement. Label renders in a code span, UntrustedText
// and @json occupy a top-level data block, and ShellWord and ShellWords render
// as POSIX words at bare argument positions in a code fence.
package prompttmpl

import (
	"encoding/json"
	"fmt"
)

// Position identifies a location in a source. Offset is a zero-based byte
// offset. Line and Column are one-based; Column counts bytes.
type Position struct {
	File         string
	Offset       int
	Line, Column int
}

// Code identifies a diagnostic independently of its wording.
type Code string

const (
	Syntax            Code = "syntax"
	InvalidSource     Code = "invalid-source"
	LegacyToken       Code = "legacy-token"
	InvalidReference  Code = "invalid-reference"
	UnknownName       Code = "unknown-name"
	UnknownSection    Code = "unknown-section"
	UnknownInclude    Code = "unknown-include"
	IncludeCycle      Code = "include-cycle"
	TypeMismatch      Code = "type-mismatch"
	UnguardedOptional Code = "unguarded-optional"
	EnumCoverage      Code = "enum-coverage"
	InvalidPlacement  Code = "invalid-placement"
	FenceState        Code = "fence-state"
	FenceTooLarge     Code = "fence-too-large"
	UnusedInput       Code = "unused-input"
	InvalidSchema     Code = "invalid-schema"
	MissingValue      Code = "missing-value"
	InvalidValue      Code = "invalid-value"
	DuplicateSlot     Code = "duplicate-slot"
)

// Diagnostic is a located parse, check or render failure.
type Diagnostic struct {
	Code    Code
	Pos     Position
	Message string
}

func (d Diagnostic) Error() string {
	return fmt.Sprintf("%s:%d:%d: %s: %s", d.Pos.File, d.Pos.Line, d.Pos.Column, d.Code, d.Message)
}

// Kind describes a value's shape and, for text, its interpolation policy.
type Kind uint8

const (
	Path Kind = iota + 1
	Commit
	Branch
	ID
	ShellWord
	ShellWords
	AuthorText
	UntrustedText
	Label
	Flag
	Enum
	Record
	List
	JSON
)

// String returns the stable spelling used in template metadata.
func (k Kind) String() string {
	switch k {
	case Path:
		return "path"
	case Commit:
		return "commit"
	case Branch:
		return "branch"
	case ID:
		return "id"
	case ShellWord:
		return "shell-word"
	case ShellWords:
		return "shell-words"
	case AuthorText:
		return "author-text"
	case UntrustedText:
		return "untrusted-text"
	case Label:
		return "label"
	case Flag:
		return "flag"
	case Enum:
		return "enum"
	case Record:
		return "record"
	case List:
		return "list"
	case JSON:
		return "json"
	}
	return "unknown"
}

// Type describes a JSON value. Path, Commit, Branch, ID, ShellWord, AuthorText,
// UntrustedText and Label are strings. An Enum uses strings by default or
// explicitly declared scalar JSON values. Flag is a boolean. ShellWords and
// List are arrays. Record is an object. JSON allows any JSON value.
type Type struct {
	Kind Kind
	// Fields describes a Record by JSON field name.
	Fields map[string]Field
	// Elem is the item type of a List.
	Elem *Type
	// ElemOptional permits null items. Uses of such a loop item need a
	// presence guard, just like an optional field.
	ElemOptional bool `json:",omitempty"`
	// Values is the closed case vocabulary of an Enum.
	Values []string
	// WireValues optionally gives the scalar JSON values in Values order.
	// Without it, each case name is also the corresponding JSON string.
	// Numeric case names use the exact spelling of their declared JSON value.
	WireValues []json.RawMessage `json:"omitempty"`
	// LabelLimit caps a Label in Unicode code points. Zero uses 200.
	LabelLimit int
}

// Field describes an input, or a field of a record. An optional field may be
// omitted or null. A present false, empty string or empty array is a value.
type Field struct {
	Type     *Type
	Optional bool
}

// Schema is the type environment for one entry. Families and Classes are
// the permitted case names for the model and class selectors.
type Schema struct {
	Inputs            map[string]Field
	Families, Classes []string
}

// Entry selects a template and optionally one of its top-level sections.
// File is a root-relative source name including its .tmpl.md suffix.
type Entry struct {
	File, Section string
}

// Values holds JSON inputs keyed by their declared names. The checked schema
// gives these values their kinds before the renderer uses them.
type Values map[string]json.RawMessage

// ValueSource supplies one input on first use. The bool reports whether it
// is present. A source error is returned without classifying it as absence.
type ValueSource func(name string) (json.RawMessage, bool, error)

// Target supplies model selectors. An unmatched family or class uses the
// template's default arm. OmitShared leaves the #shared parts out of Render:
// the caller delivers what RenderShared returns separately.
type Target struct {
	Family, Class string
	OmitShared    bool
}

// SharedPart is one piece of an entry's #shared parts, in order: text, a
// data value a run supplied, or the engine slot for the caller to fill.
type SharedPart struct {
	Text string
	Data *SharedData
	Slot Slot
}

// SharedData is a run-supplied value of a #shared part. It is data, never
// instructions: the caller keeps it out of any instruction channel and
// refers to it. Name is the reference the template used. Text is the value
// itself, unfenced: indented JSON when JSON is set.
type SharedData struct {
	Name string
	Text string
	JSON bool
}

// SlotKind identifies an engine-provided block.
type SlotKind uint8

const (
	ContractSlot SlotKind = iota + 1
	SubmissionSlot
	InputsSlot
	ArtifactsSlot
)

// ContractForm selects the caller's default form, compact types, or JSON Schema.
type ContractForm uint8

const (
	DefaultContract ContractForm = iota
	TypesContract
	JSONContract
)

// Slot marks where the caller supplies a generated block.
type Slot struct {
	Kind SlotKind
	Form ContractForm
}

// Part is literal or rendered text when Slot.Kind is zero, or a request for an
// engine block otherwise.
type Part struct {
	Text string
	Slot Slot
}

// Result is the ordered prompt and the declarations never referenced by the
// checked entry, including its includes and every branch.
type Result struct {
	Parts        []Part
	UnusedInputs []string
	// SharedSlots are the engine slots of the #shared parts Target.OmitShared
	// left out: the caller fills them where it delivers those parts, and does
	// not add them to this prompt.
	SharedSlots []SlotKind
}

type nodeKind uint8

const (
	textNode nodeKind = iota
	valueNode
	jsonNode
	slotNode
	indexNode
	includeNode
	ifNode
	eachNode
	matchNode
	sectionNode
	sharedNode
)

type node struct {
	kind       nodeKind
	pos        Position
	text       string
	ref        []string
	standalone bool
	after, eol string
	limit      int
	slot       Slot
	aliases    []binding
	section    string
	name       string
	cond       condition
	body       []node
	other      []node
	arms       []matchArm
	hasElse    bool
}

type binding struct {
	name string
	ref  []string
}

type conditionOp uint8

const (
	truthCond conditionOp = iota
	presentCond
	isCond
	inCond
)

type condition struct {
	ref    []string
	op     conditionOp
	not    bool
	values []string
}

type matchArm struct {
	pos   Position
	value string
	body  []node
}
