package main

// Group は、推しを選ぶ画面での期・ユニット。並び、名前、ファンネームは公式サイトの所属タレント一覧に合わせ、
// そこにファンネームがない Advent と Justice は、本人の YouTube チャンネルでの呼び方に合わせる
// https://hololive.hololivepro.com/talents/
type Group struct {
	ID, Name, Alias, Note string
	Members               []Member
}

// listed は members.toml の名前と、画面での見せ方。Name が空なら members.toml の名前を使う
type listed struct{ key, name, fans, search string }

var groups = []struct {
	Group
	listed []listed
}{
	{Group{ID: "gen0", Name: "0期生", Note: "2017年9月7日、ときのそらの初配信から"}, []listed{
		{"ときのそら", "", "そらとも", "Tokino Sora"},
		{"ロボ子さん", "", "ろぼさー", "Robocosan"},
		{"星街すいせい", "", "星詠み", "ほしまち Hoshimachi Suisei"},
		{"さくらみこ", "", "35P", "みこち Sakura Miko"},
		{"AZKi", "", "開拓者", "あずき"}}},
	{Group{ID: "gen1", Name: "1期生", Note: "2018年6月デビュー"}, []listed{
		{"アキ・ローゼンタール", "", "ロゼ隊", "Aki Rosenthal"},
		{"白上フブキ", "", "すこん部", "しらかみ Shirakami Fubuki"},
		{"夏色まつり", "", "まつりす", "なついろ Natsuiro Matsuri"},
		{"赤井はあと", "", "はあとん", "あかい はあちゃま Akai Haato"}}},
	{Group{ID: "gen2", Name: "2期生", Note: "2018年8月〜9月デビュー"}, []listed{
		{"百鬼あやめ", "", "百鬼組", "なきり Nakiri Ayame"},
		{"癒月ちょこ", "", "ちょこめいと", "ゆづき Yuzuki Choco"},
		{"大空スバル", "", "スバ友", "おおぞら Oozora Subaru"}}},
	{Group{ID: "gamers", Name: "ホロライブゲーマーズ", Note: "2018年12月〜2019年4月デビュー"}, []listed{
		{"白上フブキ", "", "すこん部", "しらかみ Shirakami Fubuki"},
		{"大神ミオ", "", "ミオファ（みおーんファミリー）", "おおかみ Ookami Mio"},
		{"猫又おかゆ", "", "おにぎりゃー", "ねこまた Nekomata Okayu"},
		{"戌神ころね", "", "ころねすきー", "いぬがみ Inugami Korone"}}},
	{Group{ID: "gen3", Name: "3期生", Alias: "ホロライブファンタジー", Note: "2019年7月〜8月デビュー"}, []listed{
		{"兎田ぺこら", "", "野うさぎ同盟", "うさだ Usada Pekora"},
		{"不知火フレア", "", "エルフレンド", "しらぬい Shiranui Flare"},
		{"白銀ノエル", "", "白銀聖騎士団", "しろがね Shirogane Noel"},
		{"宝鐘マリン", "", "宝鐘の一味", "ほうしょう 船長 Houshou Marine"}}},
	{Group{ID: "gen4", Name: "4期生", Note: "2019年12月〜2020年1月デビュー"}, []listed{
		{"角巻わため", "", "わためいと", "つのまき Tsunomaki Watame"},
		{"常闇トワ", "", "常闇眷属", "とこやみ Tokoyami Towa"},
		{"姫森ルーナ", "", "ルーナイト", "ひめもり Himemori Luna"}}},
	{Group{ID: "area15", Name: "AREA15", Note: "2020年4月デビュー"}, []listed{
		{"Risu", "アユンダ・リス", "Risuners", "Ayunda Risu"},
		{"Moona", "ムーナ・ホシノヴァ", "Moonafic", "Moona Hoshinova"},
		{"Iofi", "アイラニ・イオフィフティーン", "IOFORIA", "Airani Iofifteen"}}},
	{Group{ID: "gen5", Name: "5期生", Alias: "ねぽらぼ", Note: "2020年8月デビュー"}, []listed{
		{"雪花ラミィ", "", "雪民", "ゆきはな Yukihana Lamy"},
		{"桃鈴ねね", "", "ねっ子", "ももすず Momosuzu Nene"},
		{"獅白ぼたん", "", "SSRB", "ししろ Shishiro Botan"},
		{"尾丸ポルカ", "", "座員", "おまる Omaru Polka"}}},
	{Group{ID: "myth", Name: "Myth", Note: "2020年9月デビュー"}, []listed{
		{"Calli", "森カリオペ", "Dead Beats", "もり Mori Calliope"},
		{"Kiara", "小鳥遊キアラ", "KFP", "たかなし Takanashi Kiara"},
		{"Ina", "一伊那尓栖", "Tentacult", "にのまえいなにす Ninomae Ina'nis"}}},
	{Group{ID: "holoro", Name: "holoro", Note: "2020年12月デビュー"}, []listed{
		{"Ollie", "クレイジー・オリー", "ZOMRADE", "Kureiji Ollie"},
		{"Anya", "アーニャ・メルフィッサ", "Melfriends", "Anya Melfissa"},
		{"Reine", "パヴォリア・レイネ", "MERAKyats", "Pavolia Reine"}}},
	{Group{ID: "promise", Name: "Promise", Alias: "Project: HOPEとCouncilから", Note: "2021年7月〜8月デビュー"}, []listed{
		{"IRyS", "", "IRyStocrats", "アイリス"},
		{"Kronii", "オーロ・クロニー", "Kronies", "Ouro Kronii"},
		{"Baelz", "ハコス・ベールズ", "Brats", "Hakos Baelz"}}},
	{Group{ID: "holox", Name: "秘密結社holoX", Note: "2021年11月デビュー"}, []listed{
		{"ラプラス・ダークネス", "", "ぷらすめいと", "総帥 La+ Darknesss"},
		{"鷹嶺ルイ", "", "ルイ友", "たかね Takane Lui"},
		{"博衣こより", "", "こよりの助手くん", "はくい Hakui Koyori"},
		{"風真いろは", "", "かざま隊", "Kazama Iroha"}}},
	{Group{ID: "holoh3ro", Name: "holoh3ro", Note: "2022年3月デビュー"}, []listed{
		{"Zeta", "ベスティア・ゼータ", "Zecretary", "Vestia Zeta"},
		{"Kaela", "カエラ・コヴァルスキア", "Pemaloe", "Kaela Kovalskia"},
		{"Kobo", "こぼ・かなえる", "Kobokerz", "Kobo Kanaeru"}}},
	{Group{ID: "advent", Name: "Advent", Note: "2023年7月デビュー"}, []listed{
		{"Shiori", "シオリ・ノヴェラ", "Novelites", "Shiori Novella ノヴェライト"},
		{"Bijou", "古石ビジュー", "Pebbles", "こせき Koseki Bijou ペブルズ"},
		{"Nerissa", "ネリッサ・レイヴンクロフト", "Jailbirds", "Nerissa Ravencroft ジェイルバード"},
		{"FUWAMOCO", "フワワ＆モココ・アビスガード", "Ruffians", "FUWAMOCO フワモコ Fuwawa Mococo Abyssgard ラフィアンズ"}}},
	{Group{ID: "regloss", Name: "ReGLOSS", Note: "2023年9月デビュー"}, []listed{
		{"音乃瀬奏", "", "音の勢", "おとのせかなで Otonose Kanade"},
		{"一条莉々華", "", "秘書見習い", "いちじょうりりか Ichijou Ririka"},
		{"儒烏風亭らでん", "", "でん同士", "じゅうふうてい Juufuutei Raden"},
		{"轟はじめ", "", "真っす組", "とどろき 番長 Todoroki Hajime"}}},
	{Group{ID: "justice", Name: "Justice", Note: "2024年6月デビュー"}, []listed{
		{"Elizabeth", "エリザベス・ローズ・ブラッドフレイム", "Rosarians", "Elizabeth Rose Bloodflame ロザリアン"},
		{"Gigi", "ジジ・ムリン", "Grems", "Gigi Murin グレム"},
		{"Cecilia", "セシリア・イマーグリーン", "Otomos", "Cecilia Immergreen オトモ"},
		{"Raora", "ラオーラ・パンテーラ", "Chattini", "Raora Panthera チャッティーニ"}}},
	{Group{ID: "flowglow", Name: "FLOW GLOW", Note: "2024年11月デビュー"}, []listed{
		{"響咲リオナ", "", "響咲連合", "いさき Isaki Riona"},
		{"虎金妃笑虎", "", "ニコ担", "こがねいにこ Koganei Niko"},
		{"水宮枢", "", "すうりす", "みずみやすう Mizumiya Su"},
		{"輪堂千速", "", "ちはニック", "りんどうちはや Rindo Chihaya"},
		{"綺々羅々ヴィヴィ", "", "vivid", "きららゔぃゔぃ Kikirara Vivi"}}},
	{Group{ID: "asobi", Name: "アソビ★まわり隊！", Note: "2026年9月デビュー"}, []listed{
		{"熱千めら", "", "めら組", "あちち Achichi Mela"},
		{"宙科そぴあ", "", "SopiCrew", "そらしな Sorashina Sopia"},
		{"鈴鳴つづり", "", "配達員", "すずな Suzuna Tsuzuri"},
		{"百灯キョーコ", "", "百灯一課", "ひゃくとう Hyakuto Kyoko"}}},
	// 人ではないチャンネルは、箱推しで一緒に選ばれないよう、ユニットではなくここに置く
	{Group{ID: "official", Name: "公式チャンネル", Note: "みんなが集まる番組やお知らせに"}, []listed{
		{"ホロライブ", "ホロライブ 公式", "", "hololive"},
		{"ReGLOSS", "ReGLOSS 公式", "", "リグロス"},
		{"アソビ★まわり隊！", "アソビ★まわり隊！ 公式", "", ""},
		{"holoANroom", "holoAN", "", "ホロアン 井月みちる 花園さやか 風白ゆき"},
		{"ホロドリ", "hololive Dreams（ホロドリ）", "", "ホロライブドリームス"}}},
}

// unlisted は、Lambda 版と共通の members.toml にはあるが、Web 版では選べないチャンネル。
// 前半は活動を終えたメンバー、後半はホロライブ以外のグループ
var unlisted = []string{
	"夜空メル", "潤羽るしあ", "湊あくあ", "沙花叉クロヱ", "紫咲シオン", "天音かなた",
	"HOLOSTARSEN", "ACHRORA", "Syrios", "Flayon", "Hakka", "Shinri", "Goldbullet", "Crimzon", "羽継烏有",
	"荒咬オウガ", "夕刻ロベル", "夜十神封魔", "アステル・レダ", "奏手イヅル",
}

// arrange は、members.toml のメンバーを期・ユニットに分ける。
// 兼任のメンバーは両方の groups に出し、all には1回だけ入れる。
// まだ groups にない新しいメンバーも選べるように、最後にまとめて並べる
func arrange(members []Member) (arranged []Group, all []Member) {
	rest := map[string]Member{}
	for _, m := range members {
		rest[m.Name] = m
	}
	for _, name := range unlisted {
		delete(rest, name)
	}
	placed := map[string]bool{}
	add := func(g Group) {
		if len(g.Members) == 0 {
			return
		}
		arranged = append(arranged, g)
		for _, m := range g.Members {
			if !placed[m.ChannelID] {
				placed[m.ChannelID] = true
				all = append(all, m)
			}
		}
	}
	for _, source := range groups {
		g := source.Group
		for _, l := range source.listed {
			m, ok := rest[l.key]
			if !ok {
				continue
			}
			m.Search, m.Fans, m.profile = l.key+" "+l.search, l.fans, profiles[l.key]
			if l.name != "" {
				m.Name = l.name
			}
			g.Members = append(g.Members, m)
		}
		add(g)
	}
	others := Group{ID: "others", Name: "そのほか"}
	for _, m := range members {
		if _, ok := rest[m.Name]; ok && !placed[m.ChannelID] {
			others.Members = append(others.Members, m)
		}
	}
	add(others)
	return arranged, all
}

type oshiGroup struct {
	Group
	All    bool // 箱推し
	Folded bool // スマホでは折りたたむ
}

// unfoldedOshi は、スマホで折りたたまずに出す推しの目安。この人数を超えたら、次の期・ユニットから折りたたむ
const unfoldedOshi = 6

type oshiGroups []oshiGroup

// Folded は、スマホで折りたたむ人数
func (groups oshiGroups) Folded() (count int) {
	for _, g := range groups {
		if g.Folded {
			count += len(g.Members)
		}
	}
	return count
}

// oshi は、選んだ推しを期・ユニットごとにまとめる。兼任のメンバーは、箱推しの方か、先に並ぶ方にだけ出す
func oshi(groups []Group, favorites map[string]bool) oshiGroups {
	picked := make([]oshiGroup, len(groups))
	shown := map[string]bool{}
	for i, g := range groups {
		all := g.ID != "official" && g.ID != "others"
		for _, m := range g.Members {
			all = all && favorites[m.ChannelID]
		}
		if picked[i] = (oshiGroup{Group: g, All: all}); all {
			for _, m := range g.Members {
				shown[m.ChannelID] = true
			}
		}
	}
	var result oshiGroups
	count := 0
	for _, g := range picked {
		if !g.All {
			members := g.Members
			g.Members = nil
			for _, m := range members {
				if favorites[m.ChannelID] && !shown[m.ChannelID] {
					shown[m.ChannelID] = true
					g.Members = append(g.Members, m)
				}
			}
		}
		if len(g.Members) > 0 {
			g.Folded = count >= unfoldedOshi
			count += len(g.Members)
			result = append(result, g)
		}
	}
	return result
}
