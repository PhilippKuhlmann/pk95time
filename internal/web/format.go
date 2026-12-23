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
		"selected": {"Ausgewählt", "green"}, "candidate": {"Kandidat", "green"}, "outlier": {"Ausreißer", "amber"},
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
		"ip_missing": "settings", "ip_conflict": "settings", "port_in_use": "settings",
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
	// tones: the badge colours of PK95 Design (site/bausteine/badges.html)
	tones = map[string]string{"green": "pk-badge--green", "blue": "pk-badge--blue", "amber": "pk-badge--yellow",
		"rose": "pk-badge--red", "gray": ""}
)

func validOption(opts []option, v string) bool {
	for _, o := range opts {
		if o.Value == v {
			return true
		}
	}
	return false
}

// badge returns label and badge class of a state ("–" and gray when unknown).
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

// pointLabel: the time of a chart point; it is also the first column of the chart's table and the
// head of its tooltip, so it carries the date where the range spans days.
func pointLabel(at int64, rng string) string {
	switch rng {
	case "24h":
		return fromMs(at).Format("15:04")
	case "90d":
		return fromMs(at).Format("02.01.2006")
	}
	return fromMs(at).Format("02.01. 15:04")
}

// ---------------------------------------------------------------- charts

// chartData is what pk95-ui.js draws from <div class="pk-chart" data-pk-chart>
// (site/bausteine/diagramme.html). html/template writes it as JSON with < escaped.
type chartData struct {
	Type       string        `json:"type"`
	Label      string        `json:"label"`
	LabelsName string        `json:"labelsName"`
	Unit       string        `json:"unit,omitempty"`
	Labels     []string      `json:"labels"`
	Series     []chartSeries `json:"series"`
	Extra      *chartExtra   `json:"extra,omitempty"`
}

// chartExtra: one more number per point, shown on hover and in the table, not drawn.
type chartExtra struct {
	Name   string    `json:"name"`
	Values []float64 `json:"values"`
}

type chartSeries struct {
	Name   string     `json:"name"`
	Color  string     `json:"color"`
	Values []*float64 `json:"values"`
}

func value(v float64) *float64 { return &v }

// makeOffsetChart: the offset of the host clock over time with its sign (positive: the clock is
// ahead). Points without a time source are the yellow series and leave a gap in the blue one, so
// each time has its value in exactly one series (the chart draws the first series on top: an
// overlapping yellow line would be hidden). Below 1 ms the unit is µs.
func makeOffsetChart(points []offsetPoint, rng string) chartData {
	top := 0.0
	for _, p := range points {
		top = math.Max(top, math.Abs(p.OffsetMS))
	}
	unit, scale := "ms", 1.0
	if top < 1 {
		unit, scale = "µs", 1000
	}
	c := chartData{Type: "lines", Label: "Abweichung der Uhr im Zeitverlauf", LabelsName: "Zeit", Unit: unit}
	all := chartSeries{Name: "Mit Zeitquelle", Color: "blue"}
	bad := chartSeries{Name: "Ohne Zeitquelle", Color: "yellow"}
	anyBad := false
	for _, p := range points {
		v := value(math.Round(p.OffsetMS*scale*100) / 100)
		c.Labels = append(c.Labels, pointLabel(p.At, rng))
		if p.State != "synced" {
			all.Values = append(all.Values, nil)
			bad.Values = append(bad.Values, v)
			anyBad = true
		} else {
			all.Values = append(all.Values, v)
			bad.Values = append(bad.Values, nil)
		}
	}
	c.Series = []chartSeries{all}
	if anyBad {
		c.Series = append(c.Series, bad)
	}
	return c
}

// makeRequestsChart: answered and refused NTP requests per period (requests include the refused).
func makeRequestsChart(points []requestPoint, rng string) chartData {
	c := chartData{Type: "bars", Label: "NTP-Anfragen im Zeitverlauf", LabelsName: "Zeit"}
	answered := chartSeries{Name: "Beantwortet", Color: "blue"}
	refused := chartSeries{Name: "Abgewiesen", Color: "red"}
	clients := &chartExtra{Name: "Clients"}
	for _, p := range points {
		requests := float64(max(0, p.Requests))
		dropped := math.Min(requests, float64(max(0, p.Dropped)))
		c.Labels = append(c.Labels, pointLabel(p.At, rng))
		answered.Values = append(answered.Values, value(requests-dropped))
		refused.Values = append(refused.Values, value(dropped))
		clients.Values = append(clients.Values, float64(p.Clients))
	}
	c.Series = []chartSeries{answered, refused}
	c.Extra = clients
	return c
}
