package sysprompt

import (
	"strings"
	"testing"
)

func TestValidateSplitTag(t *testing.T) {
	for _, good := range []string{DefaultSplitTag, "sys", "My_Prompt-1", "a"} {
		if err := ValidateSplitTag(good); err != nil {
			t.Errorf("ValidateSplitTag(%q) = %v, want nil", good, err)
		}
	}
	for _, bad := range []string{
		"",
		" core_instructions",
		"core_instructions ",
		"1abc",
		"-abc",
		"a<b",
		"a b",
		strings.Repeat("a", maxSplitTagLen+1),
		"intro",
		"INTRO",
		"Instructions",
		"history",
		"system",
		"USER_REQUEST",
		"ADDITIONAL_METADATA",
	} {
		if err := ValidateSplitTag(bad); err == nil {
			t.Errorf("ValidateSplitTag(%q) = nil, want error", bad)
		}
	}
}

func TestSplit(t *testing.T) {
	t.Run("core plus trailing harness context", func(t *testing.T) {
		in := "<core_instructions>\nBe concise and accurate.\n</core_instructions>\n\n<env>\nPlatform: linux\n</env>\n\n<available_skills>...</available_skills>"
		got, err := Split(in, DefaultSplitTag)
		if err != nil {
			t.Fatalf("Split err = %v", err)
		}
		if got.System != "Be concise and accurate." {
			t.Errorf("System = %q", got.System)
		}
		if got.Intro != "<env>\nPlatform: linux\n</env>\n\n<available_skills>...</available_skills>" {
			t.Errorf("Intro = %q", got.Intro)
		}
	})

	t.Run("surrounding text before and after", func(t *testing.T) {
		in := "Prefix note\n\n<my_sys>\nCore rules\n</my_sys>\n\nSuffix context"
		got, err := Split(in, "my_sys")
		if err != nil {
			t.Fatalf("Split err = %v", err)
		}
		if got.System != "Core rules" {
			t.Errorf("System = %q", got.System)
		}
		if got.Intro != "Prefix note\n\nSuffix context" {
			t.Errorf("Intro = %q", got.Intro)
		}
	})

	t.Run("only tagged block produces empty intro", func(t *testing.T) {
		got, err := Split("  <core_instructions>Only core</core_instructions>  ", DefaultSplitTag)
		if err != nil {
			t.Fatalf("Split err = %v", err)
		}
		if got.System != "Only core" || got.Intro != "" {
			t.Errorf("got = %+v", got)
		}
	})

	t.Run("rejects invalid inputs fail-closed", func(t *testing.T) {
		cases := []string{
			"",
			"   \n  ",
			"Plain system prompt without tags",
			"<core_instructions>unclosed",
			"missing open</core_instructions>",
			"</core_instructions>reversed<core_instructions>",
			"<core_instructions>   \n\t </core_instructions>",
			"<core_instructions>first</core_instructions>\n<core_instructions>second</core_instructions>",
			"<core_instructions>outer <core_instructions>nested</core_instructions></core_instructions>",
			"<core_instructions>ok</core_instructions> extra </core_instructions>",
			"<core_instructions>ok</core_instructions>\nA </intro> B",
			"<intro>pre</intro>\n<core_instructions>ok</core_instructions>",
			"<core_instructions>ok</core_instructions>\n<INTRO>upper</INTRO>",
		}
		for _, tc := range cases {
			if got, err := Split(tc, DefaultSplitTag); err == nil {
				t.Errorf("Split(%q) succeeded with %+v, want error", tc, got)
			}
		}
	})
}
