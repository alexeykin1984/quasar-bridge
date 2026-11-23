package bridge

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const MusicAssistantRoute = "music_assistant"

func MusicAssistantPrefixRule(prefixes []string) (RoutingRule, error) {
	ordered := slices.Clone(prefixes)
	slices.SortStableFunc(ordered, func(a, b string) int {
		return len(strings.Fields(b)) - len(strings.Fields(a))
	})
	alternatives := make([]string, 0, len(ordered))
	for _, prefix := range ordered {
		words := strings.Fields(prefix)
		if len(words) == 0 {
			return RoutingRule{}, fmt.Errorf("routing.music_assistant_prefixes: empty phrase")
		}
		for i := range words {
			words[i] = regexp.QuoteMeta(words[i])
		}
		alternatives = append(alternatives, strings.Join(words, `\s+`))
	}
	pattern := `^\s*(?:алиса[\s,]+)?(?:` + strings.Join(alternatives, "|") +
		`)[\s,:]+(?P<query>[\pL\pN][\pL\pN\s&'’().,!-]{0,99})$`
	return RoutingRule{Name: "my_music", Route: MusicAssistantRoute, Match: RoutingMatch{Regex: pattern}}, nil
}

func musicAssistantQuery(query string) string {
	query = strings.TrimSpace(query)
	switch strings.ToLower(query) {
	case "альфавиль", "альфавилль", "альфа виль":
		return "Alphaville"
	default:
		return query
	}
}
