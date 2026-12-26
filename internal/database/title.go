package database

import (
	"regexp"
	"strings"
)

var (
	titleMarkers  = regexp.MustCompile(`^(?:> *|(?:#{1,6}|[-+*]|[0-9]+[.)]|\[[ xX]\]) )+| #+$`)
	titleLink     = regexp.MustCompile(`!?\[([^\]]*)\]\([^)]*\)`)
	titleEmphasis = regexp.MustCompile(`(^| )(?:\*{1,3}([^* ][^*]*)\*{1,3}|_{1,3}([^_ ][^_]*)_{1,3}|~~([^~]+)~~)`)
)

func (c *Conversation) applyPromptTitle(prompt string) {
	if c.TitleSource == "initial" {
		if title := promptTitle(prompt); title != "" {
			c.Title, c.TitleSource = title, "prompt"
		}
	}
}

// promptTitle extracts plain text for the sidebar without a second model call.
func promptTitle(prompt string) string {
	const maxRunes = 80
	for line := range strings.Lines(prompt) {
		line = strings.Join(strings.Fields(line), " ")
		line = titleMarkers.ReplaceAllString(line, "")
		if strings.HasPrefix(line, "```") || strings.HasPrefix(line, "~~~") {
			continue
		}
		line = titleLink.ReplaceAllString(line, "$1")
		line = titleEmphasis.ReplaceAllString(line, "$1$2$3$4")
		line = strings.ReplaceAll(line, "`", "")
		if strings.Trim(line, " #+-*_~=>") == "" {
			continue
		}
		title := []rune(strings.TrimSpace(line))
		return strings.TrimSpace(string(title[:min(len(title), maxRunes)]))
	}
	return ""
}
