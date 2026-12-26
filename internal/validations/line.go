// Package validations holds the parts of tag-driven promotion ordering that need no I/O: how a
// validation is written in a git note, and the rules that decide where an environment's tag points.
//
// A validation is a record that a dry commit may deploy to an environment. The git package reads and
// writes validations; the ValidatedCommitStatus and CommitValidation controllers decide what they mean.
//
// The notes hold one other kind of line: the record that a tag was found on a commit someone moved it to
// by hand. It validates nothing. It is there so that what happened to a tag can be told from git alone.
package validations

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Sources of a validation, as written in the "source" field of a note line.
const (
	// SourceResource marks a validation submitted through a CommitValidation.
	SourceResource = "Resource"
	// SourceAutomatic marks a validation the ValidatedCommitStatus controller wrote once every upstream
	// environment succeeded on the commit.
	SourceAutomatic = "Automatic"
	// SourceGit marks a validation pushed directly as a git note. A line that names no source, or one
	// this package does not know, is read as SourceGit.
	SourceGit = "Git"
	// SourceExternal marks a line that is not a validation: the ValidatedCommitStatus controller's record
	// that it found the tag on this commit, moved there by hand.
	SourceExternal = "External"
)

// environmentRefPrefix is the namespace of the branches environments hydrate from. It must match
// git.EnvironmentRefPrefix.
const environmentRefPrefix = "promoter/dry/"

// TagName returns the name of the branch in the dry repository that an environment's hydrator reads:
// promoter/dry/<branch>, or promoter/dry/<branch>/<activePath> when the environment has an activePath. The
// names are unique whenever the environments' proposed branches are. "Tag" is kept from the first version
// of the gate, which used tags.
//
// The name is built by concatenation, not path.Join, so that an odd activePath gives a ref name git refuses
// instead of the name of another environment's ref.
func TagName(branch, activePath string) string {
	tag := environmentRefPrefix + branch
	if activePath != "" {
		tag += "/" + activePath
	}
	return tag
}

// Line is one validation as it is stored in a git note on the validated dry commit. A note holds one
// JSON line per validation, so two writers never edit the same line and git notes append works.
type Line struct {
	// At is when the validation was made. Zero when the line does not say; the notes commit's date is
	// used then.
	At time.Time
	// Target is the name of the environment tag the commit is validated for. A tag name is unique to
	// one PromotionStrategy, where an environment branch may be shared by many.
	Target string
	// Source is SourceResource, SourceAutomatic, SourceGit or SourceExternal.
	Source string
	// By names who or what validated the commit. Empty when the line does not say; the author of the
	// notes commit is used then.
	By string
	// Reason is free text given with the validation.
	Reason string
	// ID identifies the request that produced the line, so a writer that retries does not record the
	// same request twice. Optional.
	ID string
}

// wireLine is the JSON form of a Line. Only target is required.
type wireLine struct {
	Target string `json:"target"`
	Source string `json:"source,omitempty"`
	By     string `json:"by,omitempty"`
	Reason string `json:"reason,omitempty"`
	At     string `json:"at,omitempty"`
	ID     string `json:"id,omitempty"`
}

// Automatic reports whether the validation is an automatic one, which only moves a tag forward. Every
// other validation is manual and moves the tag wherever it says.
func (l Line) Automatic() bool {
	return l.Source == SourceAutomatic
}

// Validates reports whether the line validates its commit for the tag. The record of a tag moved by hand
// does not: it says where the tag was found, and never moves a tag. It is written after the move it
// records, and so after validations that have been applied since. Applied in turn, it would undo them.
func (l Line) Validates() bool {
	return l.Source != SourceExternal
}

// Marshal returns the line as it is written to a note: one JSON object with no newline.
func (l Line) Marshal() (string, error) {
	if l.Target == "" {
		return "", errors.New("validation has no target")
	}
	wire := wireLine{Target: l.Target, Source: l.Source, By: l.By, Reason: l.Reason, ID: l.ID}
	if !l.At.IsZero() {
		wire.At = l.At.UTC().Format(time.RFC3339)
	}
	data, err := json.Marshal(wire)
	if err != nil {
		return "", fmt.Errorf("failed to marshal validation: %w", err)
	}
	return string(data), nil
}

// ParseLine reads one line of a note. It returns false for anything that is not a validation: a blank
// line, text that is not a JSON object, or an object with no target. People write these lines by
// hand, so a line is never an error; it is a validation or it is ignored.
func ParseLine(text string) (Line, bool) {
	text = strings.TrimSpace(text)
	if !strings.HasPrefix(text, "{") {
		return Line{}, false
	}
	var wire wireLine
	if err := json.Unmarshal([]byte(text), &wire); err != nil {
		return Line{}, false
	}
	wire.Target = strings.TrimSpace(wire.Target)
	if wire.Target == "" {
		return Line{}, false
	}

	line := Line{Target: wire.Target, Source: SourceGit, By: wire.By, Reason: wire.Reason, ID: wire.ID}
	if wire.Source == SourceResource || wire.Source == SourceAutomatic || wire.Source == SourceExternal {
		line.Source = wire.Source
	}
	// An unreadable time is dropped rather than making the validation invalid.
	if at, err := time.Parse(time.RFC3339, wire.At); err == nil {
		line.At = at
	}
	return line, true
}

// ParseNote returns the validations in a note, in the order they appear.
func ParseNote(content string) []Line {
	var lines []Line
	for text := range strings.SplitSeq(content, "\n") {
		if line, ok := ParseLine(text); ok {
			lines = append(lines, line)
		}
	}
	return lines
}
