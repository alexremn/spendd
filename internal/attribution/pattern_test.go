package attribution

import (
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestPattern_Match(t *testing.T) {
	tests := []struct {
		pattern string
		value   string
		want    bool
	}{
		{"*", "", true},
		{"*", "anything at all", true},
		{"*", "a/b/c", true},
		{"a*", "a", true},
		{"a*", "abc", true},
		{"a*", "ba", false},
		{"*a", "a", true},
		{"*a", "cba", true},
		{"*a", "ab", false},
		{"a*b*c", "abc", true},
		{"a*b*c", "a-b-c", true},
		{"a*b*c", "abcbc", true},
		{"a*b*c", "acb", false},
		{"a*b*c", "ab", false},
		{"a*b*c", "axxc", false},
		{"a*b*b*c", "abc", false},
		{"**", "", true},
		{"**", "xyz", true},
		{"a**b", "ab", true},
		{"ab*ba", "aba", false},
		{"ab*ba", "abba", true},
		{"a*a", "a", false},
		{"a*a", "aa", true},
		{"exact", "exact", true},
		{"exact", "exactly", false},
		{"exact", "", false},
		{"a?c", "abc", false},
		{"a?c", "a?c", true},
		{"[a]", "a", false},
		{"[a]", "[a]", true},
		{"a.c", "abc", false},
		{"日本*", "日本語", true},
		{"*語", "日本語", true},
		{"日*語", "日本語", true},
		{"é", "e", false},
		{"a/*", "a/b/c", true},
		{"*/c", "a/b/c", true},
		{"a/*/c", "a/b/c", true},
		{"a/*/c", "a/c", false},
	}
	for _, tt := range tests {
		t.Run(tt.pattern+"~"+tt.value, func(t *testing.T) {
			// Act
			got := compile(tt.pattern).match(tt.value)

			// Assert
			if got != tt.want {
				t.Errorf("compile(%q).match(%q) = %v, want %v", tt.pattern, tt.value, got, tt.want)
			}
		})
	}
}

// globRegexp is the reference implementation the matcher must agree with.
func globRegexp(pattern string) (*regexp.Regexp, error) {
	parts := strings.Split(pattern, "*")
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	return regexp.Compile(`(?s)^` + strings.Join(parts, ".*") + `$`)
}

func FuzzMatch(f *testing.F) {
	seeds := [][2]string{
		{"*", ""}, {"a*b*c", "aXbYc"}, {"**", "x"}, {"a?c", "abc"}, {"[a]", "[a]"},
		{"日本*", "日本語"}, {"a/*", "a/b"}, {"ab*ba", "aba"}, {"*\n*", "x\ny"}, {"a*a*a", "aaaa"},
	}
	for _, s := range seeds {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, pattern, value string) {
		// Byte-wise and rune-wise matching agree only on valid UTF-8.
		if !utf8.ValidString(pattern) || !utf8.ValidString(value) {
			t.Skip()
		}
		re, err := globRegexp(pattern)
		if err != nil {
			t.Skip()
		}
		if got, want := compile(pattern).match(value), re.MatchString(value); got != want {
			t.Errorf("compile(%q).match(%q) = %v, regexp %s says %v", pattern, value, got, re, want)
		}
	})
}
