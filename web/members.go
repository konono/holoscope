package main

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

// Member は推しに選べるチャンネル。一覧は Lambda 版と同じ members.toml を使う
type Member struct {
	Name, ChannelID string
	Fans, Search    string // ファンネームと、絞り込みに使う読みや別名
	profile
}

var memberLine = regexp.MustCompile(`^"([^"\\]+)"\s*=\s*"(UC[\w-]{22})"$`)

// LoadMembers は、members.toml で使っている「"名前" = "チャンネル ID"」の行だけを読む
func LoadMembers(path string) ([]Member, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("MEMBERS_FILE: %w", err)
	}
	var members []Member
	seen := map[string]bool{}
	for i, line := range strings.Split(string(content), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		m := memberLine.FindStringSubmatch(line)
		if m == nil || seen[m[2]] {
			return nil, fmt.Errorf("%s:%d: invalid or duplicated member", path, i+1)
		}
		seen[m[2]] = true
		members = append(members, Member{Name: m[1], ChannelID: m[2]})
	}
	if len(members) == 0 {
		return nil, fmt.Errorf("%s has no members", path)
	}
	slices.SortFunc(members, func(a, b Member) int { return strings.Compare(a.Name, b.Name) })
	return members, nil
}

// URL は、公式サイトのタレントページを返す。公式チャンネルなど、ページがなければ空
func (m Member) URL() string {
	if m.Page == "" {
		return ""
	}
	return "https://hololive.hololivepro.com/talents/" + m.Page + "/"
}
