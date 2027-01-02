package main

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/labstack/echo/v5"
)

// comparePage は、推し全体の数を、並び替えられる表と、項目ごとのグラフで見せる画面
type comparePage struct {
	summaryPage
	Columns []column // 表の見出し。最初は推しの名前
	Rows    []compareRow
	Boards  []board
}

// column は、表の見出し。Sort は、この列で並べている時の aria-sort の値
type column struct{ Key, Label, Link, Sort string }

type compareRow struct {
	Member
	Link   string // その人の統計
	Values []value
}

// board は、1つの項目の多い順の一覧。Rest は、はじめは畳んでおく分
type board struct {
	Label, Note string
	Top, Rest   []boardRow
}

type boardRow struct {
	compareRow
	Value value
	Width int // いちばん多い人に対する割合 (%)
}

// value は、まだ分からない数なら Count が unknown になる
type value struct {
	Count int
	Unit  string
	Link  string // 数えた配信の一覧。なければ空
}

func (v value) Known() bool { return v.Count != unknown }

// measure は、比べる項目。counts は、メンバーの順
type measure struct {
	key, label, unit, note string
	show                   string // 数えた配信の一覧の種類。一覧がなければ空
	counts                 []int
}

const (
	unknown   = -1
	shownRows = 10
)

func (s *Server) compare(c *echo.Context) error {
	loaded, err := s.loadSummary(c)
	if err != nil {
		return err
	}
	shown := slices.Concat(loaded.Oshi, loaded.Also)
	if len(shown) == 0 {
		return c.Redirect(http.StatusSeeOther, "/stats")
	}
	measures, err := s.measures(c.Request().Context(), loaded.Year, shown)
	if err != nil {
		return err
	}
	p := comparePage{summaryPage: loaded}
	p.Title = "推し全体の統計"
	link := func(path string, more ...string) string {
		query := url.Values{"year": {strconv.Itoa(p.Year)}}
		if ids := p.AlsoIDs(); ids != "" {
			query.Set("also", ids)
		}
		for i := 0; i < len(more); i += 2 {
			query.Set(more[i], more[i+1])
		}
		return path + "?" + query.Encode()
	}
	for i, m := range shown {
		row := compareRow{Member: m, Link: link("/stats", "member", m.ChannelID)}
		for _, v := range measures {
			cell := value{Count: v.counts[i], Unit: v.unit}
			if v.show != "" && cell.Count > 0 {
				cell.Link = link("/stats/details", "member", m.ChannelID, "show", v.show, "from", "all")
			}
			row.Values = append(row.Values, cell)
		}
		p.Rows = append(p.Rows, row)
	}
	for i, m := range measures {
		p.Boards = append(p.Boards, newBoard(m, p.Rows, i))
	}

	// 数は多い順から、推しは選ぶ画面と同じ順から始め、もう一度押すと逆にする
	by := slices.IndexFunc(measures, func(m measure) bool { return m.key == c.QueryParam("by") })
	reverse := c.QueryParam("order") == "reverse"
	p.Columns = []column{{Key: "oshi", Label: "推し"}}
	for _, m := range measures {
		p.Columns = append(p.Columns, column{Key: m.key, Label: m.label})
	}
	for i := range p.Columns {
		order := "first"
		if i-1 == by {
			p.Columns[i].Sort = "ascending"
			if (i > 0) != reverse {
				p.Columns[i].Sort = "descending"
			}
			if !reverse {
				order = "reverse"
			}
		}
		p.Columns[i].Link = link("/stats/all", "by", p.Columns[i].Key, "order", order) + "#by-" + p.Columns[i].Key
	}
	switch {
	case by >= 0:
		sortRows(p.Rows, by, reverse)
	case reverse:
		slices.Reverse(p.Rows)
	}
	return c.Render(http.StatusOK, "compare.html", p)
}

// sortRows は、column 番目の数の多い順か、reverse なら少ない順に並べる。同じ数は元の順のまま、分からない数はいつも最後にする
func sortRows(rows []compareRow, column int, reverse bool) {
	slices.SortStableFunc(rows, func(a, b compareRow) int {
		x, y := a.Values[column], b.Values[column]
		if !reverse || !x.Known() || !y.Known() {
			return cmp.Compare(y.Count, x.Count)
		}
		return cmp.Compare(x.Count, y.Count)
	})
}

func newBoard(m measure, members []compareRow, column int) board {
	sorted := slices.Clone(members)
	sortRows(sorted, column, false)
	most := max(1, sorted[0].Values[column].Count)
	rows := make([]boardRow, len(sorted))
	for i, r := range sorted {
		rows[i] = boardRow{r, r.Values[column], max(0, r.Values[column].Count) * 100 / most}
	}
	top := min(len(rows), shownRows)
	return board{m.label, m.note, rows[:top], rows[top:]}
}

// measures は、members の1年分の数を、項目ごとに返す
func (s *Server) measures(ctx context.Context, year int, members []Member) ([]measure, error) {
	broadcasts, err := s.broadcasts(ctx, year, members...)
	if err != nil {
		return nil, err
	}
	var found []measure
	add := func(key, label, unit, show string, count func(id string) int) {
		m := measure{key: key, label: label, unit: unit, show: show}
		for _, member := range members {
			m.counts = append(m.counts, count(member.ChannelID))
		}
		found = append(found, m)
	}
	tallies, untimed := s.tallies(broadcasts), false
	tallied := func(count func(t *tally) int) func(id string) int {
		return func(id string) int { return count(cmp.Or(tallies[id], &tally{})) }
	}
	add("streams", "配信", "回", "own", tallied(func(t *tally) int { return t.Streams }))
	add("days", "配信した日", "日", "", tallied(func(t *tally) int { return t.Days() }))
	add("hours", "配信した時間", "時間", "", tallied(func(t *tally) int {
		untimed = untimed || t.Streams > t.Timed
		if t.Streams > 0 && t.Timed == 0 {
			return unknown
		}
		return t.Hours()
	}))
	if untimed {
		found[len(found)-1].note = "終わった時刻が分かる配信だけの合計です。"
	}
	add("guest", "ほかの人の配信に出演", "回", "guest", tallied(func(t *tally) int { return t.Guest }))
	add("official", "公式チャンネルに出演", "回", "official", tallied(func(t *tally) int { return t.Official }))

	// YouTube が公開している数は今の値なので、今年だけに出す
	if year != time.Now().In(jst).Year() {
		return found, nil
	}
	subscribers, viewers, err := s.store.AllNumbers(ctx)
	if err != nil {
		return nil, err
	}
	known := func(numbers map[string]int) func(id string) int {
		return func(id string) int {
			if n, ok := numbers[id]; ok {
				return n
			}
			return unknown
		}
	}
	add("subscribers", "登録者数", "人", "", known(subscribers))
	add("viewers", "最多の視聴人数", "人", "", known(viewers))
	found[len(found)-1].note = "最近の配信でいちばん多かった時の数です。"
	return found, nil
}

// tallies は、配信か出演をした全員の回数などを、チャンネル ID ごとに数える
func (s *Server) tallies(broadcasts []broadcast) map[string]*tally {
	ids, found := map[string]string{}, map[string]*tally{}
	for _, b := range broadcasts {
		var counted []string // 名前の書き方が違っても、1つの配信では1回だけ数える
		for i, name := range b.cast() {
			id, ok := ids[name]
			if !ok {
				id = s.scheduleID(name)
				ids[name] = id
			}
			if id == "" || slices.Contains(counted, id) {
				continue
			}
			counted = append(counted, id)
			if found[id] == nil {
				found[id] = &tally{}
			}
			found[id].add(b, i == 0)
		}
	}
	return found
}

// AllNumbers は、全員の今の登録者数と、残っている記録でいちばん多い視聴中の人数を返す
func (s *Store) AllNumbers(ctx context.Context) (subscribers, viewers map[string]int, err error) {
	read := func(query string) (map[string]int, error) {
		rows, err := s.db.QueryContext(ctx, query)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		numbers := map[string]int{}
		for rows.Next() {
			var id string
			var count, day int
			if err := rows.Scan(&id, &count, &day); err != nil {
				return nil, err
			}
			numbers[id] = count
		}
		return numbers, rows.Err()
	}
	// SQLite では、max() と一緒に選んだ count は、その行の値になる
	if subscribers, err = read("SELECT channel_id, count, max(day) FROM subscribers GROUP BY channel_id"); err != nil {
		return nil, nil, fmt.Errorf("subscribers: %w", err)
	}
	if viewers, err = read("SELECT channel_id, max(count), 0 FROM viewers GROUP BY channel_id"); err != nil {
		return nil, nil, fmt.Errorf("viewers: %w", err)
	}
	return subscribers, viewers, nil
}
