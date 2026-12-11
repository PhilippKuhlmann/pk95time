package web

// The answers of the API (docs/api.md) as the pages read them.

type warning struct {
	Level   string `json:"level"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type serverAddr struct {
	Address   string `json:"address"`
	Present   bool   `json:"present"`
	Listening bool   `json:"listening"`
	Error     string `json:"error"`
}

type status struct {
	Now     string `json:"now"`
	Chronyd struct {
		State    string `json:"state"`
		LastExit string `json:"last_exit"`
		Version  string `json:"version"`
	} `json:"chronyd"`
	Server struct {
		State     string      `json:"state"`
		Message   string      `json:"message"`
		IPMode    string      `json:"ip_mode"`
		Interface string      `json:"interface"`
		IPv4      *serverAddr `json:"ipv4"`
		IPv6      *serverAddr `json:"ipv6"`
	} `json:"server"`
	Sync struct {
		State        string   `json:"state"`
		Reference    string   `json:"reference"`
		ReferenceIP  string   `json:"reference_ip"`
		Stratum      int      `json:"stratum"`
		OffsetMS     *float64 `json:"offset_ms"`
		RMSOffsetMS  float64  `json:"rms_offset_ms"`
		FrequencyPPM *float64 `json:"frequency_ppm"`
		Leap         string   `json:"leap"`
		LastSyncAt   int64    `json:"last_sync_at"`
		Since        int64    `json:"since"`
	} `json:"sync"`
	Warnings []warning `json:"warnings"`
}

type netDefaults struct {
	Interface    string   `json:"interface"`
	Subnet4      string   `json:"subnet4"`
	Prefixes6    []string `json:"prefixes6"`
	HostIPs      []string `json:"host_ips"`
	IPv4         string   `json:"ipv4"`
	IPv4Source   string   `json:"ipv4_source"`
	ExistingIPv4 string   `json:"existing_ipv4"`
}

type network struct {
	IPMode   string      `json:"ip_mode"`
	IPv4     string      `json:"ipv4"`
	IPv6     string      `json:"ipv6"`
	DNSName  string      `json:"dns_name"`
	Defaults netDefaults `json:"defaults"`
}

type ntsInfo struct {
	OK         bool `json:"ok"`
	Cookies    int  `json:"cookies"`
	KEFailures int  `json:"ke_failures"`
}

type liveServer struct {
	Name     string   `json:"name"`
	Address  string   `json:"address"`
	State    string   `json:"state"`
	Stratum  int      `json:"stratum"`
	PollS    *float64 `json:"poll_s"`
	Reach    int      `json:"reach"`
	LastRxS  *float64 `json:"last_rx_s"`
	OffsetMS *float64 `json:"offset_ms"`
	ErrorMS  *float64 `json:"error_ms"`
	NTS      *ntsInfo `json:"nts"`
}

type source struct {
	ID         int64        `json:"id"`
	Kind       string       `json:"kind"`
	Preset     string       `json:"preset"`
	Address    string       `json:"address"`
	Name       string       `json:"name"`
	NTS        bool         `json:"nts"`
	IBurst     bool         `json:"iburst"`
	Prefer     bool         `json:"prefer"`
	MaxSources int          `json:"max_sources"`
	MinPoll    int          `json:"min_poll"`
	MaxPoll    int          `json:"max_poll"`
	Enabled    bool         `json:"enabled"`
	State      string       `json:"state"`
	Servers    []liveServer `json:"servers"`
}

type sourceList struct {
	Items      []source `json:"items"`
	MinSources int      `json:"min_sources"`
}

type preset struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	Pool    bool     `json:"pool"`
	Servers []string `json:"servers"`
	NTS     bool     `json:"nts"`
	Smear   bool     `json:"smear"`
	Help    string   `json:"help"`
}

type client struct {
	Address       string   `json:"address"`
	Name          string   `json:"name"`
	Family        string   `json:"family"`
	Requests      int64    `json:"requests"`
	Dropped       int64    `json:"dropped"`
	IntervalS     *float64 `json:"interval_s"`
	RequestsTotal int64    `json:"requests_total"`
	DroppedTotal  int64    `json:"dropped_total"`
	FirstSeenAt   int64    `json:"first_seen_at"`
	LastSeenAt    int64    `json:"last_seen_at"`
	LastSeenS     *float64 `json:"last_seen_s"`
}

type clientList struct {
	Items []client `json:"items"`
	Total int      `json:"total"`
}

type offsetPoint struct {
	At           int64   `json:"at"`
	OffsetMS     float64 `json:"offset_ms"`
	RMSOffsetMS  float64 `json:"rms_offset_ms"`
	FrequencyPPM float64 `json:"frequency_ppm"`
	Stratum      int     `json:"stratum"`
	State        string  `json:"state"`
}

type requestPoint struct {
	At       int64 `json:"at"`
	Requests int64 `json:"requests"`
	Dropped  int64 `json:"dropped"`
	Clients  int   `json:"clients"`
}

type stats struct {
	Offset   []offsetPoint  `json:"offset"`
	Requests []requestPoint `json:"requests"`
}

type clientSetup struct {
	Ready        bool     `json:"ready"`
	Message      string   `json:"message"`
	IPv4         string   `json:"ipv4"`
	IPv6         string   `json:"ipv6"`
	DNSName      string   `json:"dns_name"`
	Port         int      `json:"port"`
	Allow        []string `json:"allow"`
	Stratum      int      `json:"stratum"`
	Synchronized bool     `json:"synchronized"`
}
