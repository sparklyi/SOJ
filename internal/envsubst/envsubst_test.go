package envsubst

import (
	"strings"
	"testing"
)

func TestExpandResolvesEnvironmentAndDefaults(t *testing.T) {
	t.Setenv("SOJ_TEST_SET", "value")

	expanded, err := Expand("a: ${SOJ_TEST_SET}\nb: ${SOJ_TEST_UNSET:-fallback}\nc: ${SOJ_TEST_SET}\n")
	if err != nil {
		t.Fatalf("Expand() error = %v", err)
	}

	want := "a: value\nb: fallback\nc: value\n"
	if expanded != want {
		t.Fatalf("Expand() = %q, want %q", expanded, want)
	}
}

func TestExpandReportsMissingVariables(t *testing.T) {
	_, err := Expand("a: ${SOJ_TEST_MISSING}\nb: ${SOJ_TEST_ALSO_MISSING}\n")
	if err == nil {
		t.Fatal("Expand() error = nil, want missing variable error")
	}
	for _, name := range []string{"SOJ_TEST_ALSO_MISSING", "SOJ_TEST_MISSING"} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("Expand() error = %v, want %s named", err, name)
		}
	}
}

func TestExpandIgnoresComments(t *testing.T) {
	expanded, err := Expand("# ${SOJ_TEST_UNSET}\na: 1 # ${SOJ_TEST_ALSO_UNSET}\n")
	if err != nil {
		t.Fatalf("Expand() error = %v", err)
	}
	if !strings.Contains(expanded, "${SOJ_TEST_UNSET}") {
		t.Fatalf("Expand() = %q, comments must be left alone", expanded)
	}
}

func TestExpandResolvesInsideQuotedValues(t *testing.T) {
	t.Setenv("SOJ_TEST_HASH", "with#hash")

	expanded, err := Expand("a: \"${SOJ_TEST_HASH}\" # comment\n")
	if err != nil {
		t.Fatalf("Expand() error = %v", err)
	}
	if !strings.Contains(expanded, "with#hash") {
		t.Fatalf("Expand() = %q, want the value expanded", expanded)
	}
}

func TestExpandResolvesInsideQuotedScalarsAfterNodeProperties(t *testing.T) {
	t.Setenv("SOJ_TEST_PROPERTY_HASH", "expanded")

	for _, input := range []string{
		"name: &label \"prefix # ${SOJ_TEST_PROPERTY_HASH}\"\n",
		"name: !!str \"prefix # ${SOJ_TEST_PROPERTY_HASH}\"\n",
		"name: &label !!str \"prefix # ${SOJ_TEST_PROPERTY_HASH}\"\n",
	} {
		t.Run(input, func(t *testing.T) {
			expanded, err := Expand(input)
			if err != nil {
				t.Fatalf("Expand() error = %v", err)
			}
			want := strings.ReplaceAll(input, "${SOJ_TEST_PROPERTY_HASH}", "expanded")
			if expanded != want {
				t.Fatalf("Expand() = %q, want %q", expanded, want)
			}
		})
	}
}

func TestExpandResolvesQuotedFlowValuesAfterColon(t *testing.T) {
	t.Setenv("SOJ_TEST_FLOW_VALUE", "expanded")

	input := `{"name":"prefix # ${SOJ_TEST_FLOW_VALUE}"}`
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v", err)
	}
	want := `{"name":"prefix # expanded"}`
	if expanded != want {
		t.Fatalf("Expand() = %q, want %q", expanded, want)
	}
}

func TestExpandResolvesQuotedKeyAfterExplicitFlowMappingIndicator(t *testing.T) {
	t.Setenv("SOJ_TEST_EXPLICIT_KEY", "expanded")

	input := `{? 'prefix # ${SOJ_TEST_EXPLICIT_KEY}': value}`
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v", err)
	}
	want := `{? 'prefix # expanded': value}`
	if expanded != want {
		t.Fatalf("Expand() = %q, want %q", expanded, want)
	}
}

func TestExpandResolvesQuotedValueInMultilineFlowMapping(t *testing.T) {
	t.Setenv("SOJ_TEST_MULTILINE_FLOW", "expanded")

	input := "value: {\n  key: \"prefix # ${SOJ_TEST_MULTILINE_FLOW}\"\n}\n"
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v", err)
	}
	want := "value: {\n  key: \"prefix # expanded\"\n}\n"
	if expanded != want {
		t.Fatalf("Expand() = %q, want %q", expanded, want)
	}
}

func TestExpandSkipsQuotesInBlockScalarWhenFindingComments(t *testing.T) {
	t.Setenv("SOJ_TEST_BLOCK_COMMENT", "")

	input := "text: |\n  \"unclosed\n# ${SOJ_TEST_BLOCK_COMMENT}\na: 1\n"
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v, variable in comment must not be expanded", err)
	}
	if expanded != input {
		t.Fatalf("Expand() = %q, want block scalar and comment preserved as %q", expanded, input)
	}
}

func TestExpandPreservesCommentAfterBracketInPlainScalar(t *testing.T) {
	t.Setenv("SOJ_TEST_MISSING_AFTER_BRACKET", "")

	input := "a: foo [bar\nb: prefix#a:'b # ${SOJ_TEST_MISSING_AFTER_BRACKET}\n"
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v, variable in comment must not be expanded", err)
	}
	if expanded != input {
		t.Fatalf("Expand() = %q, want comment preserved as %q", expanded, input)
	}
}

func TestExpandPreservesCommentAfterSequenceItemEmptyBlockScalar(t *testing.T) {
	t.Setenv("SOJ_TEST_SEQ_BLOCK_COMMENT", "")

	input := "items:\n  - key: |\n    # same-level comment ${SOJ_TEST_SEQ_BLOCK_COMMENT}\n  - next\n"
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v, comment at the key's column must not be expanded", err)
	}
	if expanded != input {
		t.Fatalf("Expand() = %q, want comment preserved as %q", expanded, input)
	}
}

func TestExpandDefaultsInsideFlowCollectionDoNotChangeCollectionDepth(t *testing.T) {
	t.Setenv("SOJ_TEST_FLOW_DEFAULT_ONE", "")
	t.Setenv("SOJ_TEST_FLOW_DEFAULT_TWO", "")

	input := "key: [${SOJ_TEST_FLOW_DEFAULT_ONE:-one},'prefix # ${SOJ_TEST_FLOW_DEFAULT_TWO:-two}']\n"
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v", err)
	}
	want := "key: [one,'prefix # two']\n"
	if expanded != want {
		t.Fatalf("Expand() = %q, want %q", expanded, want)
	}
}

func TestExpandResolvesInsideSingleQuotedScalarWithDoubledApostrophe(t *testing.T) {
	t.Setenv("SOJ_TEST_DOUBLED_APOSTROPHE", "demo")

	input := "name: 'it''s # ${SOJ_TEST_DOUBLED_APOSTROPHE}'\n"
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v", err)
	}
	want := "name: 'it''s # demo'\n"
	if expanded != want {
		t.Fatalf("Expand() = %q, want %q", expanded, want)
	}
}

func TestExpandResolvesAfterLiteralHash(t *testing.T) {
	t.Setenv("SOJ_TEST_HASH_VALUE", "demo")

	expanded, err := Expand("name: prefix#${SOJ_TEST_HASH_VALUE}\n")
	if err != nil {
		t.Fatalf("Expand() error = %v", err)
	}
	want := "name: prefix#demo\n"
	if expanded != want {
		t.Fatalf("Expand() = %q, want %q", expanded, want)
	}
}

func TestExpandPreservesCommentAfterApostropheInPlainScalar(t *testing.T) {
	t.Setenv("SOJ_TEST_MISSING_AFTER_APOSTROPHE", "")

	input := "name: prefix#it's # ${SOJ_TEST_MISSING_AFTER_APOSTROPHE}\n"
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v, variable in comment must not be expanded", err)
	}
	if expanded != input {
		t.Fatalf("Expand() = %q, want comment preserved as %q", expanded, input)
	}
}

func TestExpandPreservesCommentAfterPunctuationInPlainScalar(t *testing.T) {
	t.Setenv("SOJ_TEST_MISSING_AFTER_PUNCTUATION", "")

	for _, input := range []string{
		"name: prefix#well-'known # ${SOJ_TEST_MISSING_AFTER_PUNCTUATION}\n",
		"name: prefix#a?'b # ${SOJ_TEST_MISSING_AFTER_PUNCTUATION}\n",
		"name: prefix#a:'b # ${SOJ_TEST_MISSING_AFTER_PUNCTUATION}\n",
		"name: value-'x # ${SOJ_TEST_MISSING_AFTER_PUNCTUATION}\n",
	} {
		t.Run(input, func(t *testing.T) {
			expanded, err := Expand(input)
			if err != nil {
				t.Fatalf("Expand() error = %v, variable in comment must not be expanded", err)
			}
			if expanded != input {
				t.Fatalf("Expand() = %q, want comment preserved as %q", expanded, input)
			}
		})
	}
}

func TestExpandResolvesQuotedSequenceItemsAfterHyphenMarker(t *testing.T) {
	t.Setenv("SOJ_TEST_SEQUENCE_VALUE", "expanded")

	input := "items:\n- 'prefix # ${SOJ_TEST_SEQUENCE_VALUE}'\n"
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v", err)
	}
	want := "items:\n- 'prefix # expanded'\n"
	if expanded != want {
		t.Fatalf("Expand() = %q, want %q", expanded, want)
	}
}

func TestExpandTreatsEmptyAsUnset(t *testing.T) {
	t.Setenv("SOJ_TEST_EMPTY", "")

	expanded, err := Expand("a: ${SOJ_TEST_EMPTY:-fallback}\n")
	if err != nil {
		t.Fatalf("Expand() error = %v", err)
	}
	if !strings.Contains(expanded, "fallback") {
		t.Fatalf("Expand() = %q, want the default", expanded)
	}

	if _, err := Expand("a: ${SOJ_TEST_EMPTY}\n"); err == nil {
		t.Fatal("Expand() error = nil, want an empty required value rejected")
	}
}

func TestExpandPreservesCommentAfterCommaApostropheInPlainBlockValue(t *testing.T) {
	t.Setenv("SOJ_TEST_MISSING_AFTER_COMMA", "")

	for _, input := range []string{
		"name: a,'b # ${SOJ_TEST_MISSING_AFTER_COMMA}\n",
		"name: a, 'b # ${SOJ_TEST_MISSING_AFTER_COMMA}\n",
	} {
		t.Run(input, func(t *testing.T) {
			expanded, err := Expand(input)
			if err != nil {
				t.Fatalf("Expand() error = %v, variable in comment must not be expanded", err)
			}
			if expanded != input {
				t.Fatalf("Expand() = %q, want comment preserved as %q", expanded, input)
			}
		})
	}
}

func TestExpandResolvesQuotedFlowItemAfterComma(t *testing.T) {
	t.Setenv("SOJ_TEST_FLOW_COMMA", "expanded")

	for _, tc := range []struct{ input, want string }{
		{"key: [a,'prefix # ${SOJ_TEST_FLOW_COMMA}'] # note\n", "key: [a,'prefix # expanded'] # note\n"},
		{"key: [a, 'prefix # ${SOJ_TEST_FLOW_COMMA}'] # note\n", "key: [a, 'prefix # expanded'] # note\n"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			expanded, err := Expand(tc.input)
			if err != nil {
				t.Fatalf("Expand() error = %v", err)
			}
			if expanded != tc.want {
				t.Fatalf("Expand() = %q, want %q", expanded, tc.want)
			}
		})
	}
}

func TestExpandHonorsExplicitBlockScalarIndentation(t *testing.T) {
	for _, tc := range []struct{ name, input string }{
		{"top level", "text: |2\n # note ${SOJ_TEST_UNSET}\nnext: x\n"},
		{"sequence item", "- |2\n # note ${SOJ_TEST_UNSET}\n- x\n"},
		{"keyed sequence item", "- key: |2\n   # note ${SOJ_TEST_UNSET}\n  next: x\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expanded, err := Expand(tc.input)
			if err != nil {
				t.Fatalf("Expand() error = %v, comment at less than the explicit indentation must not be expanded", err)
			}
			if expanded != tc.input {
				t.Fatalf("Expand() = %q, want %q", expanded, tc.input)
			}
		})
	}
}

func TestExpandExpandsExplicitBlockScalarContent(t *testing.T) {
	t.Setenv("SOJ_TEST_BLOCK_CONTENT", "expanded")

	input := "text: |2\n  line ${SOJ_TEST_BLOCK_CONTENT}\n # note\nnext: x\n"
	want := "text: |2\n  line expanded\n # note\nnext: x\n"
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v", err)
	}
	if expanded != want {
		t.Fatalf("Expand() = %q, want %q", expanded, want)
	}
}

func TestExpandPreservesCommentAfterBracketAndApostropheInPlainScalar(t *testing.T) {
	t.Setenv("SOJ_TEST_MISSING_BRACKET_QUOTE", "")

	input := "name: a['b\n# ${SOJ_TEST_MISSING_BRACKET_QUOTE}\n"
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v, comment after plain-scalar bracket must stay a comment", err)
	}
	if expanded != input {
		t.Fatalf("Expand() = %q, want %q", expanded, input)
	}
}

func TestExpandPreservesCommentAfterBlockHeaderTextInsideQuote(t *testing.T) {
	t.Setenv("SOJ_TEST_MISSING_HEADER_QUOTE", "")

	input := "name: \"example: |\n  end\"\n# ${SOJ_TEST_MISSING_HEADER_QUOTE}\n"
	expanded, err := Expand(input)
	if err != nil {
		t.Fatalf("Expand() error = %v, block header inside an open quote must not start a block scalar", err)
	}
	if expanded != input {
		t.Fatalf("Expand() = %q, want %q", expanded, input)
	}
}
