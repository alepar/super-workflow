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

// Type describes a JSON value. Path, Commit, Branch, ID, ShellWord, AuthorText,
// UntrustedText, Label and Enum are strings. Flag is a boolean. ShellWords and
// List are arrays. Record is an object. JSON allows any JSON value.
type Type struct {
	Kind Kind
	// Fields describes a Record by JSON field name.
	Fields map[string]Field
	// Elem is the item type of a List.
	Elem *Type
	// Values is the closed string vocabulary of an Enum.
	Values []string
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

// Target supplies model selectors. An unmatched family or class uses the
// template's default arm.
type Target struct {
	Family, Class string
}

// SlotKind identifies an engine-provided block.
type SlotKind uint8

const (
	ContractSlot SlotKind = iota + 1
	SubmissionSlot
	InputsSlot
	ArtifactsSlot
)

// ContractForm selects the caller's default contract form or compact types.
type ContractForm uint8

const (
	DefaultContract ContractForm = iota
	TypesContract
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
