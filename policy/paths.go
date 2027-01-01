package policy

import (
	"path"
	"slices"
	"strings"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// Paths holds patterns of paths beneath the root of a run, with slashes. In a pattern * and ? stand for letters of one
// name and ** for any number of names. A pattern holds for what it names and for all below it, so secrets holds for
// secrets/key too, and **/.env for every .env. More patterns are stricter.
//
// Patterns are compared without regard to the case of letters, because on some disks Secrets is the same as secrets. A
// pattern that is broken holds for every path.
type Paths struct {
	Deny     []string // agent.paths.deny: can be neither read nor written, and a list leaves it out
	ReadOnly []string // agent.paths.readonly: cannot be written
	Stranger []string // agent.paths.stranger: reading it marks the run. ** marks the run from its first entry
}

// MayRead says whether a path can be read.
func (p Paths) MayRead(at string) bool { return !holds(p.Deny, at) }

// MayWrite says whether a path can be written.
func (p Paths) MayWrite(at string) bool { return !holds(p.Deny, at) && !holds(p.ReadOnly, at) }

// IsStranger says whether a path holds what a stranger has written.
func (p Paths) IsStranger(at string) bool { return holds(p.Stranger, at) }

// AllStranger says whether everything beneath the root comes from a stranger.
func (p Paths) AllStranger() bool {
	return slices.ContainsFunc(p.Stranger, func(s string) bool { return path.Clean(s) == "**" })
}

func holds(patterns []string, at string) bool {
	names := split(at)
	return slices.ContainsFunc(patterns, func(p string) bool { return matches(split(p), names) })
}

// split gives the names of a path in the form in which they are compared.
func split(p string) []string {
	p = path.Clean("/" + norm.NFC.String(cases.Fold().String(norm.NFC.String(p))))
	if p == "/" {
		return nil
	}
	return strings.Split(p[1:], "/")
}

func matches(pattern, names []string) bool {
	switch {
	case len(pattern) == 0:
		return true
	case pattern[0] == "**":
		for i := range len(names) + 1 {
			if matches(pattern[1:], names[i:]) {
				return true
			}
		}
		return false
	}
	if _, err := path.Match(pattern[0], ""); err != nil {
		return true
	}
	if len(names) == 0 {
		return false
	}
	ok, err := path.Match(pattern[0], names[0])
	return err != nil || ok && matches(pattern[1:], names[1:])
}
