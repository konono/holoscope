package main

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const memorialDays = 30 // この日数以内の記念日を画面に出す

// memorial は、誕生日か初配信の周年
type memorial struct {
	Member
	Who, What string // 「さくらみこ」「誕生日」など
	Icon      string
	Days      int // あと何日か。0なら今日
	Date      time.Time
}

func (m memorial) Day() string { return fmt.Sprintf("%d月%d日", m.Date.Month(), m.Date.Day()) }

func (m memorial) When() string {
	switch m.Days {
	case 0:
		return "今日"
	case 1:
		return "明日"
	}
	return fmt.Sprintf("あと%d日", m.Days)
}

// Countdown は「あと3日で6周年」「明日 誕生日」のように、何の日かと残りの日数を1つにまとめる
func (m memorial) Countdown() string {
	if m.Days > 1 {
		return m.When() + "で" + m.What
	}
	return m.When() + " " + m.What
}

// next は、today 以降で最初の month 月 day 日を返す。2月29日は、ない年には2月28日とする
func next(today time.Time, month, day int) time.Time {
	for year := today.Year(); ; year++ {
		date := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
		if int(date.Month()) != month {
			date = date.AddDate(0, 0, -1)
		}
		if !date.Before(today) {
			return date
		}
	}
}

// memorials は、memorialDays 日以内の記念日を近い順に返す
func memorials(members []Member, now time.Time) []memorial {
	now = now.In(jst)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	var result []memorial
	add := func(m memorial) {
		if m.Days = int(m.Date.Sub(today).Hours() / 24); m.Days <= memorialDays {
			result = append(result, m)
		}
	}
	for _, m := range members {
		for _, birthday := range strings.Split(m.Birthday, ",") {
			date, who, _ := strings.Cut(birthday, " ")
			if t, err := time.Parse(time.DateOnly, "2000-"+date); err == nil {
				if who == "" {
					who = m.Name
				}
				add(memorial{Member: m, Who: who, What: "誕生日", Icon: "🎂", Date: next(today, int(t.Month()), t.Day())})
			}
		}
		if debut, err := time.Parse(time.DateOnly, m.Debut); err == nil {
			date := next(today, int(debut.Month()), debut.Day())
			if years := date.Year() - debut.Year(); years > 0 {
				add(memorial{Member: m, Who: m.Name, What: fmt.Sprintf("%d周年", years), Icon: "🎉", Date: date})
			}
		}
	}
	slices.SortStableFunc(result, func(a, b memorial) int { return a.Days - b.Days })
	return result
}

// memberColors は、メンバーの色を /members.css として出す。CSP で style 属性を使えないため、別のファイルにする
func memberColors(members []Member) string {
	var css strings.Builder
	for _, m := range members {
		if m.Color != "" {
			fmt.Fprintf(&css, "[data-member=%q]{--member:%s}\n", m.ChannelID, m.Color)
		}
	}
	return css.String()
}
