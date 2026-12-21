package cli

// BridgePeerProbeResult records the result of a single HTTPS reachability
// probe against one BridgePeerTarget. The result is intentionally simple —
// this helper performs a smoke check, not uptime monitoring.
type BridgePeerProbeResult struct {
	Slug       string `json:"slug"`
	URL        string `json:"url"`
	Port       int    `json:"port"`
	StatusCode int    `json:"statusCode,omitempty"`
	State      string `json:"state"`
	Detail     string `json:"detail,omitempty"`
}

// ReachabilityCell records a single source→destination cell of the pond
// reachability matrix. Note carries the honest caveat for non-trivial cells
// (operator-side bridges, asymmetric reach, …).
type ReachabilityCell struct {
	From  string `json:"from"`
	To    string `json:"to"`
	State string `json:"state"`
	Note  string `json:"note,omitempty"`
}

// PondReachabilityMatrix describes a per-pond reachability matrix for API
// consumers; the doctor command does not emit it. Members lists every transport
// observed in the pond (so callers can interpret the per-row meaning), and
// Cells is the dense matrix indexed by (from, to) transport pair.
type PondReachabilityMatrix struct {
	Pond       string             `json:"pond"`
	Members    []BridgePeer       `json:"members"`
	Breakdown  map[string]int     `json:"breakdown"`
	Transports []string           `json:"transports"`
	Cells      []ReachabilityCell `json:"cells"`
}
