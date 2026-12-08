package chrony

// Parsers for `chronyc -c` (CSV) output. The field order follows chrony 4.x client.c
// (print_report in CSV mode: no units, offsets in seconds with 9 decimals, intervals as integers).

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Never is chronyc's "no value" for uint32 intervals (e.g. LastRx of a source that never answered).
const Never = 4294967295

// LocalRefID is the reference id of the local clock (`local` directive): 127.127.1.1.
const LocalRefID = "7F7F0101"

// Tracking is `chronyc -c tracking`.
type Tracking struct {
	RefID          string  // hex, 8 chars
	RefAddr        string  // IP address of the reference ("" for none or the local clock)
	Stratum        int     //
	RefTime        float64 // Unix seconds of the last clock update
	Correction     float64 // seconds; positive = the clock is slow ("System time")
	LastOffset     float64 // seconds
	RMSOffset      float64 // seconds
	Frequency      float64 // ppm; positive = the clock is fast
	ResidFreq      float64 // ppm
	Skew           float64 // ppm
	RootDelay      float64 // seconds
	RootDispersion float64 // seconds
	UpdateInterval float64 // seconds
	Leap           string  // Normal | Insert second | Delete second | Not synchronised
}

// Synchronised reports whether chronyd follows a remote source.
func (t Tracking) Synchronised() bool {
	return t.RefID != "00000000" && t.RefID != LocalRefID && t.Stratum > 0 && t.Leap != "Not synchronised"
}

// Local reports whether chronyd serves from its own clock (local stratum, orphan).
func (t Tracking) Local() bool { return t.RefID == LocalRefID }

// LeapState maps the leap status to the API value.
func (t Tracking) LeapState() string {
	switch t.Leap {
	case "Normal":
		return "normal"
	case "Insert second":
		return "insert"
	case "Delete second":
		return "delete"
	default:
		return "unsynchronised"
	}
}

func csvLines(out []byte) [][]string {
	var rows [][]string
	for _, l := range strings.Split(string(out), "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		rows = append(rows, strings.Split(l, ","))
	}
	return rows
}

type fieldReader struct {
	f   []string
	err error
}

func (r *fieldReader) str(i int) string {
	if i >= len(r.f) {
		r.fail(i)
		return ""
	}
	return strings.TrimSpace(r.f[i])
}

func (r *fieldReader) float(i int) float64 {
	v, err := strconv.ParseFloat(r.str(i), 64)
	if err != nil {
		r.fail(i)
	}
	return v
}

func (r *fieldReader) int(i int) int64 {
	s := r.str(i)
	if s == "-" {
		return 127
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		r.fail(i)
	}
	return v
}

func (r *fieldReader) fail(i int) {
	if r.err == nil {
		r.err = fmt.Errorf("field %d of %q", i, strings.Join(r.f, ","))
	}
}

// ParseTracking parses `chronyc -c tracking`.
func ParseTracking(out []byte) (Tracking, error) {
	rows := csvLines(out)
	if len(rows) != 1 || len(rows[0]) < 14 {
		return Tracking{}, fmt.Errorf("tracking: unexpected output %q", strings.TrimSpace(string(out)))
	}
	r := fieldReader{f: rows[0]}
	t := Tracking{
		RefID: strings.ToUpper(r.str(0)), RefAddr: r.str(1), Stratum: int(r.int(2)), RefTime: r.float(3),
		Correction: r.float(4), LastOffset: r.float(5), RMSOffset: r.float(6), Frequency: r.float(7),
		ResidFreq: r.float(8), Skew: r.float(9), RootDelay: r.float(10), RootDispersion: r.float(11),
		UpdateInterval: r.float(12), Leap: r.str(13),
	}
	if !looksLikeIP(t.RefAddr) {
		t.RefAddr = ""
	}
	return t, r.err
}

func looksLikeIP(s string) bool {
	return s != "" && (strings.Count(s, ".") == 3 || strings.Contains(s, ":")) && !strings.ContainsAny(s, " ()")
}

// RefTimeMS returns the last update as Unix milliseconds (0 for none).
func (t Tracking) RefTimeMS() int64 {
	if t.RefTime <= 0 {
		return 0
	}
	return int64(t.RefTime * 1000)
}

// SourceRow is one line of `chronyc -c sources`.
type SourceRow struct {
	Mode     string  // ^ server, = peer, # reference clock
	State    string  // * + - x ~ ?
	Address  string  // IP address (or the name with -N)
	Name     string  // configured name (filled by Client.Sources)
	Stratum  int     //
	Poll     int     // log2 seconds
	Reach    int     // 8-bit register
	LastRx   int64   // seconds since the last sample, Never if none
	Offset   float64 // adjusted offset in seconds; positive = the local clock is ahead of the source
	Measured float64 // seconds
	Error    float64 // seconds
}

// ParseSources parses `chronyc -c sources`.
func ParseSources(out []byte) ([]SourceRow, error) {
	var res []SourceRow
	for _, f := range csvLines(out) {
		r := fieldReader{f: f}
		reach, err := strconv.ParseInt(r.str(5), 8, 32)
		if err != nil {
			r.fail(5)
		}
		s := SourceRow{
			Mode: r.str(0), State: r.str(1), Address: r.str(2), Stratum: int(r.int(3)), Poll: int(r.int(4)),
			Reach: int(reach), LastRx: r.int(6), Offset: r.float(7), Measured: r.float(8), Error: r.float(9),
		}
		if r.err != nil {
			return nil, r.err
		}
		res = append(res, s)
	}
	return res, nil
}

// SelectState maps the chrony state character to the API state.
func (s SourceRow) SelectState() string {
	if s.Reach == 0 {
		return "unreachable"
	}
	switch s.State {
	case "*":
		return "selected"
	case "+":
		return "candidate"
	case "-":
		return "outlier"
	case "x":
		return "falseticker"
	default: // ~ too variable, ? unusable
		return "unusable"
	}
}

// SourceStatsRow is one line of `chronyc -c sourcestats`.
type SourceStatsRow struct {
	Address string
	Samples int
	Runs    int
	Span    int64
	Freq    float64 // ppm
	Skew    float64 // ppm
	Offset  float64 // seconds
	StdDev  float64 // seconds
}

// ParseSourceStats parses `chronyc -c sourcestats`.
func ParseSourceStats(out []byte) ([]SourceStatsRow, error) {
	var res []SourceStatsRow
	for _, f := range csvLines(out) {
		r := fieldReader{f: f}
		s := SourceStatsRow{Address: r.str(0), Samples: int(r.int(1)), Runs: int(r.int(2)), Span: r.int(3),
			Freq: r.float(4), Skew: r.float(5), Offset: r.float(6), StdDev: r.float(7)}
		if r.err != nil {
			return nil, r.err
		}
		res = append(res, s)
	}
	return res, nil
}

// AuthRow is one line of `chronyc -c authdata`.
type AuthRow struct {
	Address    string
	Mode       string // - | SK | NTS
	KeyID      int64
	KeyType    int
	KeyLength  int
	LastKEAgo  int64
	KEAttempts int
	NAK        int
	Cookies    int
	CookieLen  int
}

// ParseAuthData parses `chronyc -c authdata`.
func ParseAuthData(out []byte) ([]AuthRow, error) {
	var res []AuthRow
	for _, f := range csvLines(out) {
		r := fieldReader{f: f}
		a := AuthRow{Address: r.str(0), Mode: r.str(1), KeyID: r.int(2), KeyType: int(r.int(3)),
			KeyLength: int(r.int(4)), LastKEAgo: r.int(5), KEAttempts: int(r.int(6)), NAK: int(r.int(7)),
			Cookies: int(r.int(8)), CookieLen: int(r.int(9))}
		if r.err != nil {
			return nil, r.err
		}
		res = append(res, a)
	}
	return res, nil
}

// ClientRow is one line of `chronyc -c clients`.
type ClientRow struct {
	Address     string
	NTPHits     int64
	NTPDrops    int64
	NTPInterval int   // log2 seconds, 127 = none
	LastNTPAgo  int64 // seconds, Never if none
}

// ParseClients parses `chronyc -c clients` (also with -r).
func ParseClients(out []byte) ([]ClientRow, error) {
	var res []ClientRow
	for _, f := range csvLines(out) {
		r := fieldReader{f: f}
		c := ClientRow{Address: r.str(0), NTPHits: r.int(1), NTPDrops: r.int(2), NTPInterval: int(r.int(3)),
			LastNTPAgo: r.int(5)}
		if r.err != nil {
			return nil, r.err
		}
		res = append(res, c)
	}
	return res, nil
}

// ParseMeasurements reads the last line of chronyd's measurements.log:
// date time IP L St 123 567 ABCD LP RP Score Offset PeerDelay PeerDisp RootDelay RootDisp Refid MTxRx.
// Offset there is positive when the source is ahead of the local clock.
func ParseMeasurements(log []byte) (ProbeResult, bool) {
	var res ProbeResult
	found := false
	for _, l := range strings.Split(string(log), "\n") {
		f := strings.Fields(l)
		if len(f) < 13 || len(f[0]) != 10 || f[0][4] != '-' {
			continue
		}
		if _, err := time.Parse("2006-01-02", f[0]); err != nil {
			continue
		}
		st, err1 := strconv.Atoi(f[4])
		off, err2 := strconv.ParseFloat(f[11], 64)
		delay, err3 := strconv.ParseFloat(f[12], 64)
		if err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		res = ProbeResult{Address: f[2], Stratum: st, OffsetMS: round3(off * 1000), DelayMS: round3(delay * 1000)}
		found = true
	}
	return res, found
}

func round3(v float64) float64 {
	if v < 0 {
		return -float64(int64(-v*1000+0.5)) / 1000
	}
	return float64(int64(v*1000+0.5)) / 1000
}
