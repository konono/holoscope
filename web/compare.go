package main

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/labstack/echo/v5"
)

// comparePage は、推し全体を1つの表に並べる画面
type comparePage struct {
	summaryPage
	By       int // 並べる順に使う Measures の番号
	Measures []measure
	Rows     []compareRow
	Untimed  bool // 終わった時刻が分からず、時間に入っていない配信がある
}

type measure struct{ Key, Label, Unit string }

var (
	yearMeasures = []measure{{"streams", "配信", "回"}, {"days", "配信した日", "日"}, {"hours", "配信した時間", "時間"},
		{"guest", "ほかの人の配信に出演", "回"}, {"official", "公式チャンネルに出演", "回"}}
	// YouTube が公開している数。今の値なので、今年の画面だけに出す
	nowMeasures = []measure{{"subscribers", "登録者数", "人"}, {"viewers", "最多の視聴人数", "人"}}
)

type compareRow struct {
	Member
	Values []int // Measures と同じ順。まだ分からない数は unknown
	Width  int   // 並べる順に使う数の、いちばん多い人に対する割合 (%)
}

const unknown = -1

func (s *Server) compare(c *echo.Context) error {
	ctx := c.Request().Context()
	loaded, err := s.loadSummary(c)
	if err != nil {
		return err
	}
	shown := slices.Concat(loaded.Oshi, loaded.Also)
	if len(shown) == 0 {
		return c.Redirect(http.StatusSeeOther, "/stats")
	}
	broadcasts, err := s.broadcasts(ctx, loaded.Year, shown...)
	if err != nil {
		return err
	}
	p := comparePage{summaryPage: loaded, Measures: yearMeasures}
	p.Title = "推し全体の統計"
	var subscribers, viewers map[string]int
	if p.Year == time.Now().In(jst).Year() {
		p.Measures = slices.Concat(yearMeasures, nowMeasures)
		if subscribers, viewers, err = s.store.AllNumbers(ctx); err != nil {
			return err
		}
	}
	p.By = max(0, slices.IndexFunc(p.Measures, func(m measure) bool { return m.Key == c.QueryParam("by") }))

	known := func(numbers map[string]int, id string) int {
		if n, ok := numbers[id]; ok {
			return n
		}
		return unknown
	}
	tallies := s.tallies(broadcasts)
	for _, m := range shown {
		t := cmp.Or(tallies[m.ChannelID], &tally{})
		hours := t.Hours()
		if t.Streams > 0 && t.Timed == 0 {
			hours = unknown
		}
		p.Untimed = p.Untimed || t.Streams > t.Timed
		values := []int{t.Streams, t.Days(), hours, t.Guest, t.Official, known(subscribers, m.ChannelID), known(viewers, m.ChannelID)}
		p.Rows = append(p.Rows, compareRow{Member: m, Values: values[:len(p.Measures)]})
	}
	// 同じ数なら、推しの順のままにする
	slices.SortStableFunc(p.Rows, func(a, b compareRow) int { return cmp.Compare(b.Values[p.By], a.Values[p.By]) })
	if most := p.Rows[0].Values[p.By]; most > 0 {
		for i := range p.Rows {
			p.Rows[i].Width = max(0, p.Rows[i].Values[p.By]) * 100 / most
		}
	}
	return c.Render(http.StatusOK, "compare.html", p)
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
