package database

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPromptTitle(t *testing.T) {
	for _, tc := range []struct{ name, prompt, want string }{
		{"blank", "\n \t\r\n", ""},
		{"only formatting", "#\n---\n* * *\n>\n```go\n```", ""},
		{"first meaningful line", "\r\n ---\r\n  ##  Fix\t the   build  ###\r\nMore detail", "Fix the build"},
		{"nested markers", "> 1. [x] **Review** _this_ ~~draft~~", "Review this draft"},
		{"link and code", "- Read [docs](https://example.test) for `my_go_app`", "Read docs for my_go_app"},
		{"fenced code", "```go\nfmt.Println(42)\n```", "fmt.Println(42)"},
		{"plain punctuation", "C# + C++ in api_v1_test", "C# + C++ in api_v1_test"},
		{"multiplication", "What is 2 * 3 * 4?", "What is 2 * 3 * 4?"},
		{"unicode limit", strings.Repeat("界", 79) + "🌍more", strings.Repeat("界", 79) + "🌍"},
		{"trim cut space", strings.Repeat("a", 79) + " word", strings.Repeat("a", 79)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, promptTitle(tc.prompt))
		})
	}
}
