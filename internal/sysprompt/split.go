package sysprompt

import (
	"errors"
	"fmt"
	"strings"
)

// DefaultSplitTag is the default XML-style tag name wrapping the core system
// instructions that remain in the upstream system prompt while any surrounding
// harness-appended sections move to the first user message.
const DefaultSplitTag = "core_instructions"

const maxSplitTagLen = 64

// reservedSplitTags are tags used internally by agyrelay or agy; allowing them
// as the client split delimiter would conflict with prompt framing.
var reservedSplitTags = map[string]bool{
	"instructions":         true,
	"history":              true,
	"system":               true,
	"additional-context":   true,
	"intro":                true,
	"user":                 true,
	"assistant":            true,
	"tool-result":          true,
	"assistant-tool-call":  true,
	"user_request":         true,
	"additional_metadata":  true,
	"system_message":       true,
	"user_settings_change": true,
}

// SplitResult holds the two halves produced by Split.
type SplitResult struct {
	// System is the trimmed core instructions inside <tag>...</tag>.
	System string
	// Intro is any trimmed text outside <tag>...</tag> (before and/or after),
	// joined by a blank line. Empty when nothing surrounds the block.
	Intro string
}

// ValidateSplitTag checks that tag is a safe XML-like tag name that does not
// collide with internal framing tags.
func ValidateSplitTag(tag string) error {
	if tag == "" {
		return errors.New("system_prompt_tag must not be empty")
	}
	if len(tag) > maxSplitTagLen {
		return fmt.Errorf("system_prompt_tag must be at most %d characters", maxSplitTagLen)
	}
	for i := 0; i < len(tag); i++ {
		c := tag[i]
		isLetter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return errors.New("system_prompt_tag must start with an ASCII letter")
			}
			continue
		}
		if !isLetter && !isDigit && c != '_' && c != '-' {
			return errors.New("system_prompt_tag may contain only ASCII letters, digits, '_' and '-'")
		}
	}
	if reservedSplitTags[strings.ToLower(tag)] {
		return fmt.Errorf("system_prompt_tag %q conflicts with an internal tag", tag)
	}
	return nil
}

// Split extracts the single <tag>...</tag> block from system as core system
// instructions and collects any surrounding text into Intro. It fails closed
// when system is empty, the tags are missing/unclosed/misordered/duplicated,
// or the block is blank.
func Split(system, tag string) (SplitResult, error) {
	if err := ValidateSplitTag(tag); err != nil {
		return SplitResult{}, err
	}
	openTag := "<" + tag + ">"
	closeTag := "</" + tag + ">"
	if strings.TrimSpace(system) == "" {
		return SplitResult{}, fmt.Errorf("system prompt is required and must wrap core instructions in %s...%s", openTag, closeTag)
	}

	openIdx := strings.Index(system, openTag)
	if openIdx < 0 {
		return SplitResult{}, fmt.Errorf("system prompt must wrap core instructions in %s...%s", openTag, closeTag)
	}
	closeIdx := strings.Index(system, closeTag)
	if closeIdx < 0 {
		return SplitResult{}, fmt.Errorf("system prompt has %s without matching %s", openTag, closeTag)
	}
	if closeIdx < openIdx {
		return SplitResult{}, fmt.Errorf("system prompt has %s before %s", closeTag, openTag)
	}
	afterOpen := openIdx + len(openTag)
	if strings.Contains(system[afterOpen:], openTag) {
		return SplitResult{}, fmt.Errorf("system prompt contains multiple or nested %s tags", openTag)
	}
	afterClose := closeIdx + len(closeTag)
	if strings.Contains(system[afterClose:], closeTag) {
		return SplitResult{}, fmt.Errorf("system prompt contains multiple %s tags", closeTag)
	}

	inner := strings.TrimSpace(system[afterOpen:closeIdx])
	if inner == "" {
		return SplitResult{}, fmt.Errorf("%s...%s block must not be empty", openTag, closeTag)
	}

	before := strings.TrimSpace(system[:openIdx])
	after := strings.TrimSpace(system[afterClose:])
	var intro string
	switch {
	case before != "" && after != "":
		intro = before + "\n\n" + after
	case before != "":
		intro = before
	default:
		intro = after
	}
	lowerIntro := strings.ToLower(intro)
	if strings.Contains(lowerIntro, "<intro>") || strings.Contains(lowerIntro, "</intro>") {
		return SplitResult{}, errors.New("surrounding system sections outside the split tag must not contain <intro> or </intro>")
	}
	return SplitResult{System: inner, Intro: intro}, nil
}
