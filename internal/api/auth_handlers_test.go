package api

import "testing"

func TestSanitizeNext(t *testing.T) {
	cases := []struct {
		name  string
		input string
		want  string
	}{
		{"empty", "", ""},
		{"simple_path", "/dashboard", "/dashboard"},
		{"path_with_query", "/dashboard?tab=events", "/dashboard?tab=events"},
		{"deep_path", "/a/b/c?x=1&y=2", "/a/b/c?x=1&y=2"},
		// Absolute / scheme-relative — reject
		{"absolute_http", "http://evil.com/", ""},
		{"absolute_https", "https://evil.com/", ""},
		{"scheme_relative", "//evil.com/", ""},
		// Backslash / mixed normalization
		{"backslash_host", "/\\evil.com", ""},
		{"backslash_path", "/foo\\bar", ""},
		// JavaScript / data URIs
		{"javascript_uri", "javascript:alert(1)", ""},
		{"data_uri", "data:text/html,<script>", ""},
		{"relative_no_leading_slash", "foo/bar", ""},
		// Control chars (CR/LF → header injection)
		{"cr_in_path", "/foo\rbar", ""},
		{"lf_in_path", "/foo\nbar", ""},
		{"tab_in_path", "/foo\tbar", ""},
		{"nul_in_path", "/foo\x00bar", ""},
		{"del_in_path", "/foo\x7fbar", ""},
		// Unicode line separators — log poisoning vector
		{"lsep_2028", "/foo\u2028bar", ""},
		{"psep_2029", "/foo\u2029bar", ""},
		// @ in path is LEGAL (path segment), not a host marker
		{"at_in_path", "/@user/repos", "/@user/repos"},
		// Fragment — allowed
		{"fragment", "/page#section", "/page#section"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := sanitizeNext(c.input)
			if got != c.want {
				t.Errorf("sanitizeNext(%q) = %q, want %q", c.input, got, c.want)
			}
		})
	}
}
