package node

import (
	"errors"
	"fmt"
	"io/fs"
)

// routeRule is a fixed sentence of these files. Refusals are made of nothing else, so no word of a script and no
// system error, which names paths, can get into them.
type routeRule string

func (r routeRule) Error() string { return string(r) }

// fixedRule turns the reason a program was not trusted into a rule.
func fixedRule(err error) routeRule {
	var rule routeRule
	switch {
	case errors.As(err, &rule):
		return rule
	case errors.Is(err, fs.ErrNotExist):
		return "the file does not exist"
	case errors.Is(err, fs.ErrPermission):
		return "the file or a directory above it cannot be read"
	}
	return "the file cannot be checked"
}

// routePlace is a line of the launcher script being checked, 0 for the script as a whole. program says in fixed words
// which program named there is looked at, and is empty for the script itself.
type routePlace struct {
	file    string
	line    int
	program routeRule
}

func (p routePlace) reject(rule routeRule) error { return &routeRejection{p.file, p.line, rule} }

// rejectProgram refuses the program named at p, or the script itself.
func (p routePlace) rejectProgram(err error) error { return p.reject(p.program + fixedRule(err)) }

// routeRejection says why a Codex launcher script was refused.
type routeRejection struct {
	file string
	line int
	rule routeRule
}

func (r *routeRejection) Error() string {
	if r.line > 0 {
		return fmt.Sprintf("%s:%d: %s", r.file, r.line, r.rule)
	}
	return r.file + ": " + string(r.rule)
}

// routeAudit keeps the first rule a sandbox launcher script broke.
type routeAudit struct {
	line int
	rule routeRule
}

// fail records the rule and returns false, so a check can end with it.
func (a *routeAudit) fail(line int, rule routeRule) bool {
	if a.rule == "" {
		a.line, a.rule = line, rule
	}
	return false
}

func (a *routeAudit) rejection(file string) error {
	rule := a.rule
	if rule == "" {
		rule = "it does not start Codex in a sandbox in a way Persona can check"
	}
	return &routeRejection{file, a.line, rule}
}
