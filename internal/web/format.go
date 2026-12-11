package web

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// The labels and formatting of Core's Time pages (app/Modules/Time/Concerns/TimePage.php).

type stateLabel struct{ Label, Tone string }

type option struct{ Value, Label string }

var (
	syncStates = map[string]stateLabel{
		"starting": {"Startet", "blue"}, "synced": {"Synchron", "green"},
		"local": {"Lokale Uhr", "amber"}, "unsynced": {"Nicht synchron", "rose"},
	}
	serverStates = map[string]stateLabel{
		"serving": {"Antwortet", "green"}, "port_in_use": {"Port 123 belegt", "rose"},
		"ip_missing": {"Adresse fehlt", "rose"}, "ip_conflict": {"Adresse doppelt vergeben", "rose"},
		"unconfigured": {"Nicht eingerichtet", "amber"}, "disabled": {"Ausgeschaltet", "gray"},
	}
	sourceStates = map[string]stateLabel{
		"ok": {"Erreichbar", "green"}, "pending": {"Wartet auf Antwort", "blue"},
		"unreachable": {"Nicht erreichbar", "rose"}, "nts_failed": {"NTS fehlgeschlagen", "rose"},
		"disabled": {"Ausgeschaltet", "gray"},
	}
	serverLiveStates = map[string]stateLabel{
		"selected": {"Ausgewählt", "green"}, "candidate": {"Kandidat", "blue"}, "outlier": {"Ausreißer", "amber"},
		"falseticker": {"Falschläufer", "rose"}, "unusable": {"Unbrauchbar", "gray"}, "unreachable": {"Nicht erreichbar", "rose"},
	}
	stateMaps = map[string]map[string]stateLabel{
		"sync": syncStates, "server": serverStates, "source": sourceStates, "live": serverLiveStates,
	}
	chronydStates = map[string]string{"running": "läuft", "starting": "startet", "restarting": "startet neu",
		"stopped": "gestoppt", "backup": "angehalten (Sicherung)"}
	leapLabels = map[string]string{"normal": "keine", "insert": "wird eingefügt", "delete": "wird entfernt",
		"unsynchronised": "unbekannt"}
	kinds   = map[string]string{"preset": "Vorlage", "pool": "Pool", "server": "Server"}
	ipModes = []option{
		{"managed", "PK95 Time legt die Adresse selbst an (empfohlen)"},
		{"existing", "Adresse ist im LXC schon eingerichtet (z. B. net1)"},
	}
	// warning code → the page that deals with it
	warningPages = map[string]string{
		"ip_missing": "settings", "ip_conflict": "settings",
		"unsynced": "sources", "local": "sources", "source_unreachable": "sources", "few_sources": "sources", "mixed_smear": "sources",
	}
	pageLinks = map[string]string{"settings": "Zu den Einstellungen", "sources": "Zu den Zeitquellen", "overview": "Zur Übersicht"}
	ranges    = []option{{"24h", "24 Stunden"}, {"7d", "7 Tage"}, {"30d", "30 Tage"}, {"90d", "90 Tage"}}
	windows   = []option{{"1", "1 Stunde"}, {"24", "24 Stunden"}, {"168", "7 Tage"}, {"720", "30 Tage"}}
	families  = map[string]string{"ipv4": "IPv4", "ipv6": "IPv6"}
	// poll interval as chrony's log2 seconds → label
	polls = []option{{"4", "16 s"}, {"5", "32 s"}, {"6", "64 s"}, {"7", "128 s"}, {"8", "256 s (4 min)"},
		{"9", "512 s (9 min)"}, {"10", "1024 s (17 min)"}, {"11", "2048 s (34 min)"}, {"12", "4096 s (68 min)"},
		{"13", "8192 s (2,3 h)"}, {"14", "16384 s (4,6 h)"}, {"15", "32768 s (9 h)"}, {"16", "65536 s (18 h)"},
		{"17", "131072 s (36 h)"}}
	tones = map[string]string{
		"green": "bg-green-100 text-green-800 dark:bg-green-900/60 dark:text-green-100",
		"blue":  "bg-cerulean-100 text-cerulean-800 dark:bg-cerulean-900/60 dark:text-cerulean-100",
		"amber": "bg-amber-100 text-amber-900 dark:bg-amber-900/60 dark:text-amber-100",
		"rose":  "bg-rose-100 text-rose-800 dark:bg-rose-900/60 dark:text-rose-100",
		"gray":  "bg-gray-100 text-gray-700 dark:bg-gray-700 dark:text-gray-200",
	}
)

func validOption(opts []option, v string) bool {
	for _, o := range opts {
		if o.Value == v {
			return true
		}
	}
	return false
}

// badge returns label and tone classes of a state ("–" and gray when unknown).
func badge(kind, state string) stateLabel {
	if l, ok := stateMaps[kind][state]; ok {
		return stateLabel{l.Label, tones[l.Tone]}
	}
	if state == "" {
		state = "–"
	}
	return stateLabel{state, tones["gray"]}
}

// number formats like PHP's number_format(v, dec, ',', '.').
func number(v float64, dec int) string {
	s := strconv.FormatFloat(math.Abs(v), 'f', dec, 64)
	whole, frac, _ := strings.Cut(s, ".")
	var b strings.Builder
	if v < 0 && strings.Trim(s, "0.") != "" {
		b.WriteByte('-')
	}
	for i, c := range whole {
		if i > 0 && (len(whole)-i)%3 == 0 {
			b.WriteByte('.')
		}
		b.WriteRune(c)
	}
	if frac != "" {
		b.WriteByte(',')
		b.WriteString(frac)
	}
	return b.String()
}

// ms: "0,412 ms", "12,3 ms", "1,52 s" without sign.
func ms(v float64) string {
	a := math.Abs(v)
	switch {
	case a < 1:
		return number(a, 3) + " ms"
	case a < 10:
		return number(a, 2) + " ms"
	case a < 1000:
		return number(a, 1) + " ms"
	case a < 60000:
		return number(a/1000, 2) + " s"
	}
	s := int(math.Round(a / 1000))
	return fmt.Sprintf("%d min %d s", s/60, s%60)
}

// signedMs: "+0,412 ms" / "−1,20 ms", "–" for nil.
func signedMs(v *float64) string {
	if v == nil {
		return "–"
	}
	if *v < 0 {
		return "−" + ms(*v)
	}
	return "+" + ms(*v)
}

func signedMsOf(v float64) string { return signedMs(&v) }

// ppm: "−12,304 ppm", "–" for nil.
func ppm(v *float64) string {
	if v == nil {
		return "–"
	}
	sign := ""
	if *v < 0 {
		sign = "−"
	}
	return sign + number(math.Abs(*v), 3) + " ppm"
}

// seconds: "33 s", "17 min", "2 h", "3 Tage".
func seconds(v float64) string {
	s := int(math.Round(v))
	switch {
	case s < 120:
		return fmt.Sprintf("%d s", s)
	case s < 7200:
		return fmt.Sprintf("%d min", s/60)
	case s < 172800:
		return fmt.Sprintf("%d h", s/3600)
	}
	return fmt.Sprintf("%d Tage", s/86400)
}

// lastRx of a server: nil while it never answered.
func lastRx(v *float64) string {
	if v == nil {
		return "noch keine Antwort"
	}
	return "vor " + seconds(*v)
}

// reachBits: the 8-bit reach register, oldest poll first.
func reachBits(reach int) []bool {
	bits := make([]bool, 8)
	for i := 7; i >= 0; i-- {
		bits[7-i] = (reach>>i)&1 == 1
	}
	return bits
}

func reachLabel(reach int) string {
	n := 0
	for _, b := range reachBits(reach) {
		if b {
			n++
		}
	}
	return fmt.Sprintf("%d von 8 letzten Abfragen beantwortet", n)
}

// compact: 41230 → "41.230", 1.2e6 → "1,2 Mio.".
func compact(n float64) string {
	if n >= 1e6 {
		return number(n/1e6, 1) + " Mio."
	}
	return number(n, 0)
}

// Times are shown in the process's time zone (TZ, the image has tzdata).
func fromMs(v int64) time.Time { return time.UnixMilli(v).In(time.Local) }

// when: "14.11.2026, 08:14", "–" for 0.
func when(v int64) string {
	if v == 0 {
		return "–"
	}
	return fromMs(v).Format("02.01.2006, 15:04")
}

// ago: "vor 5 Minuten" (as Carbon's diffForHumans in German), "–" for 0.
func ago(v int64, now time.Time) string {
	if v == 0 {
		return "–"
	}
	d := now.Sub(time.UnixMilli(v))
	prefix := "vor "
	if d < 0 {
		d, prefix = -d, "in "
	}
	s := int64(d / time.Second)
	unit := func(n int64, one, many string) string {
		if n <= 1 {
			return prefix + "1 " + one
		}
		return fmt.Sprintf("%s%d %s", prefix, n, many)
	}
	switch {
	case s < 60:
		return unit(s, "Sekunde", "Sekunden")
	case s < 3600:
		return unit(s/60, "Minute", "Minuten")
	case s < 86400:
		return unit(s/3600, "Stunde", "Stunden")
	case s < 7*86400:
		return unit(s/86400, "Tag", "Tagen")
	case s < 30*86400:
		return unit(s/(7*86400), "Woche", "Wochen")
	case s < 365*86400:
		return unit(s/(30*86400), "Monat", "Monaten")
	}
	return unit(s/(365*86400), "Jahr", "Jahren")
}

// pointLabel: the time of day for 24 h, else the date.
func pointLabel(at int64, rng string) string {
	if rng == "24h" {
		return fromMs(at).Format("15:04")
	}
	return fromMs(at).Format("02.01.")
}

// pointTip: "08.12. 14:05", "08.12.2026" for daily points.
func pointTip(at int64, rng string) string {
	if rng == "90d" {
		return fromMs(at).Format("02.01.2006")
	}
	return fromMs(at).Format("02.01. 15:04")
}

// ---------------------------------------------------------------- charts

type margins struct{ Top, Right, Bottom, Left float64 }

type gridLine struct {
	Y     float64
	Label string
	Base  bool
}

type axisLabel struct {
	X    float64
	Text string
}

type band struct{ X, W float64 }

type offsetDot struct {
	X, Y float64
	Band band
	Bad  bool
	Tip  string
}

type offsetChart struct {
	Width, Height, PlotH float64
	M                    margins
	Grid                 []gridLine
	Labels               []axisLabel
	Path                 string
	Dots                 []offsetDot
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

func fmtNum(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

// niceStep: a nice axis step (Proxy's), also below 1 for sub-millisecond offsets.
func niceStep(span float64, ticks int) float64 {
	if span <= 0 {
		return 1
	}
	raw := span / float64(ticks)
	pow := math.Pow(10, math.Floor(math.Log10(raw)))
	n := raw / pow
	nice := 10.0
	switch {
	case n <= 1:
		nice = 1
	case n <= 2:
		nice = 2
	case n <= 5:
		nice = 5
	}
	if span >= 1 {
		return math.Max(1, nice*pow)
	}
	return nice * pow
}

// makeOffsetChart: the offset line over time (TimePage::offsetChart); the axis includes 0.
func makeOffsetChart(points []offsetPoint, rng string) offsetChart {
	const width, height = 1000.0, 220.0
	m := margins{Top: 8, Right: 4, Bottom: 22, Left: 62}
	plotW := width - m.Left - m.Right
	plotH := height - m.Top - m.Bottom
	lo, hi := 0.0, 0.0
	for _, p := range points {
		lo, hi = math.Min(lo, p.OffsetMS), math.Max(hi, p.OffsetMS)
	}
	step := niceStep(math.Max(hi-lo, 0.001), 4)
	lo = math.Floor(lo/step) * step
	hi = math.Max(lo+step, math.Ceil(hi/step)*step)
	y := func(v float64) float64 { return m.Top + plotH - (v-lo)/(hi-lo)*plotH }
	n := max(1, len(points))
	slot := plotW / float64(n)
	c := offsetChart{Width: width, Height: height, PlotH: plotH, M: m}
	for v := lo; v <= hi+step/1000; v += step {
		base := math.Abs(v) < step/1000
		label := v
		if base {
			label = 0
		}
		c.Grid = append(c.Grid, gridLine{Y: round1(y(v)) + 0.5, Label: signedMsOf(label), Base: base})
	}
	every := max(1, int(math.Ceil(float64(n)/math.Max(1, math.Floor(plotW/90)))))
	var path strings.Builder
	for i, p := range points {
		x := round1(m.Left + slot*float64(i) + slot/2)
		py := round1(y(p.OffsetMS))
		if i == 0 {
			path.WriteString("M")
		} else {
			path.WriteString("L")
		}
		path.WriteString(fmtNum(x) + " " + fmtNum(py))
		if i%every == 0 {
			c.Labels = append(c.Labels, axisLabel{X: x, Text: pointLabel(p.At, rng)})
		}
		off, freq := p.OffsetMS, p.FrequencyPPM
		tip := pointTip(p.At, rng) + "\nAbweichung " + signedMs(&off) + "\nSchwankung " + ms(p.RMSOffsetMS) +
			"\nFrequenz " + ppm(&freq) + "\nStratum " + strconv.Itoa(p.Stratum) + " · " + badge("sync", p.State).Label
		c.Dots = append(c.Dots, offsetDot{X: x, Y: py, Band: band{X: round1(m.Left + slot*float64(i)), W: round1(slot)},
			Bad: p.State == "local" || p.State == "unsynced", Tip: tip})
	}
	c.Path = path.String()
	return c
}

type barSeg struct {
	Dropped    bool
	X, Y, H, W float64
}

type requestBar struct {
	Band band
	Segs []barSeg
	Tip  string
}

type requestsChart struct {
	Width, Height, PlotH float64
	M                    margins
	Grid                 []gridLine
	Labels               []axisLabel
	Bars                 []requestBar
}

// makeRequestsChart: answered and dropped requests stacked per point (TimePage::requestsChart).
func makeRequestsChart(points []requestPoint, rng string) requestsChart {
	const width, height = 1000.0, 200.0
	m := margins{Top: 8, Right: 4, Bottom: 22, Left: 52}
	plotW := width - m.Left - m.Right
	plotH := height - m.Top - m.Bottom
	top := 0.0
	for _, p := range points {
		top = math.Max(top, float64(p.Requests))
	}
	step := niceStep(top, 3)
	top = math.Max(step, math.Ceil(top/step)*step)
	y := func(v float64) float64 { return m.Top + plotH - (v/top)*plotH }
	n := max(1, len(points))
	slot := plotW / float64(n)
	barW := slot - 0.5
	if slot > 6 {
		barW = slot - 2
	}
	barW = math.Min(24, math.Max(1, barW))
	c := requestsChart{Width: width, Height: height, PlotH: plotH, M: m}
	for v := 0.0; v <= top+0.001; v += step {
		c.Grid = append(c.Grid, gridLine{Y: round1(y(v)) + 0.5, Label: compact(v), Base: v == 0})
	}
	every := max(1, int(math.Ceil(float64(n)/math.Max(1, math.Floor(plotW/90)))))
	for i, p := range points {
		if i%every == 0 {
			c.Labels = append(c.Labels, axisLabel{X: round1(m.Left + slot*float64(i) + slot/2), Text: pointLabel(p.At, rng)})
		}
		requests := float64(max(0, p.Requests))
		dropped := math.Min(requests, float64(max(0, p.Dropped)))
		x := round1(m.Left + slot*float64(i) + (slot-barW)/2)
		bar := requestBar{Band: band{X: round1(m.Left + slot*float64(i)), W: round1(slot)},
			Tip: pointTip(p.At, rng) + "\n" + compact(float64(p.Requests)) + " Anfragen, " + compact(float64(p.Dropped)) +
				" abgewiesen\n" + strconv.Itoa(p.Clients) + " Clients"}
		if requests-dropped > 0 {
			bar.Segs = append(bar.Segs, barSeg{X: x, Y: round1(y(requests - dropped)), W: round1(barW),
				H: round1(math.Max(1, y(0)-y(requests-dropped)))})
		}
		if dropped > 0 {
			bar.Segs = append(bar.Segs, barSeg{Dropped: true, X: x, Y: round1(y(requests)), W: round1(barW),
				H: round1(math.Max(1, y(requests-dropped)-y(requests)))})
		}
		c.Bars = append(c.Bars, bar)
	}
	return c
}
