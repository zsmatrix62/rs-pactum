package tdx

import (
	"context"
	"net"
	"strconv"
	"time"
)

const (
	// endpointRefreshInterval controls how often the client reloads endpoint
	// state (enabled flags, operator changes) from the database.
	endpointRefreshInterval = 30 * time.Second
	// endpointFailureCooldown keeps a failed server out of rotation briefly
	// while allowing the other candidates to serve requests.
	endpointFailureCooldown = 30 * time.Second
	// endpointErrorLimit bounds last_error stored in memory/database.
	endpointErrorLimit = 240
)

// EndpointStatus is the persisted availability mark for a TDX server.
type EndpointStatus string

const (
	EndpointUnknown     EndpointStatus = "unknown"
	EndpointAvailable   EndpointStatus = "available"
	EndpointUnavailable EndpointStatus = "unavailable"
)

// EndpointSeed is the initial candidate inserted when the endpoint table is
// empty for the first time.
type EndpointSeed struct {
	Name     string
	Address  string
	Priority int
}

// Endpoint is one row of TDX server availability state.
type Endpoint struct {
	Name                string
	Address             string
	Enabled             bool
	Status              string
	ConsecutiveFailures int
	CooldownUntil       *time.Time
	LastCheckedAt       *time.Time
	LastSuccessAt       *time.Time
	LastFailureAt       *time.Time
	LatencyMS           *int
	LastError           string
	Priority            int
}

// EndpointStore persists TDX candidate endpoints and their availability marks.
type EndpointStore interface {
	EnsureTDXServers(ctx context.Context, seeds []EndpointSeed, now time.Time) error
	ListTDXServers(ctx context.Context) ([]Endpoint, error)
	RecordTDXServerSuccess(ctx context.Context, address string, latencyMS int, now time.Time) error
	RecordTDXServerFailure(ctx context.Context, address, errMsg string, cooldownUntil time.Time, now time.Time) error
}

// defaultServerEntries mirrors redshift-x/crates/tdxfeed PRIMARY_SERVERS +
// BACKUP_SERVERS; the order is also the initial round-robin order.
var defaultServerEntries = []struct {
	name string
	host string
	port int
}{
	{"国泰君安12", "117.34.114.18", 7709},
	{"华林8", "220.178.55.86", 7709},
	{"119.97.185.59", "119.97.185.59", 7709},
	{"上海电信Z1", "180.153.18.170", 7709},
	{"通达信深圳9", "159.75.55.232", 7709},
	{"116.205.163.254", "116.205.163.254", 7709},
	{"安信15", "59.36.5.11", 7709},
	{"杭州电信J3", "218.75.126.9", 7709},
	{"华林5", "218.106.92.182", 7709},
	{"110.41.147.114", "110.41.147.114", 7709},
	{"杭州电信J4", "115.238.90.165", 7709},
	{"广发1", "119.29.19.242", 7709},
	{"杭州电信J1", "60.191.117.167", 7709},
	{"杭州电信J2", "115.238.56.198", 7709},
	{"杭州联通J2", "60.12.136.250", 7709},
	{"123.60.84.66", "123.60.84.66", 7709},
	{"中信短线宝21", "58.67.221.146", 7709},
	{"124.70.199.56", "124.70.199.56", 7709},
	{"123.60.73.44", "123.60.73.44", 7709},
	{"124.71.187.72", "124.71.187.72", 7709},
	{"国泰君安上海", "103.251.85.94", 7709},
	{"124.71.9.153", "124.71.9.153", 7709},
	{"MAC专用138", "121.36.248.138", 7709},
	{"MAC专用165", "121.37.207.165", 7709},
	{"国泰君安7", "117.34.114.13", 7709},
	{"国泰君安8", "117.34.114.14", 7709},
	{"国泰君安10", "117.34.114.16", 7709},
	{"国泰君安11", "117.34.114.17", 7709},
	{"国泰君安9", "117.34.114.15", 7709},
	{"国泰君安13", "117.34.114.20", 7709},
	{"华林7", "220.178.55.71", 7709},
	{"中信短线宝23", "115.238.90.170", 7709},
	{"华林6", "218.106.92.183", 7709},
	{"124.71.187.122", "124.71.187.122", 7709},
	{"121.36.225.169", "121.36.225.169", 7709},
	{"123.60.70.228", "123.60.70.228", 7709},
	{"124.70.133.119", "124.70.133.119", 7709},
	{"中信短线宝22", "60.12.136.251", 7709},
	{"116.205.171.132", "116.205.171.132", 7709},
	{"116.205.183.150", "116.205.183.150", 7709},
}

// DefaultServerSeeds returns the built-in candidate pool used when neither
// addresses nor base_url is configured explicitly.
func DefaultServerSeeds() []EndpointSeed {
	out := make([]EndpointSeed, 0, len(defaultServerEntries))
	for i, e := range defaultServerEntries {
		out = append(out, EndpointSeed{
			Name:     e.name,
			Address:  net.JoinHostPort(e.host, strconv.Itoa(e.port)),
			Priority: i,
		})
	}
	return out
}

// DefaultAddresses returns the built-in candidate addresses in priority order.
func DefaultAddresses() []string {
	seeds := DefaultServerSeeds()
	out := make([]string, len(seeds))
	for i, s := range seeds {
		out[i] = s.Address
	}
	return out
}

func endpointsFromSeeds(seeds []EndpointSeed) []Endpoint {
	out := make([]Endpoint, 0, len(seeds))
	for _, s := range seeds {
		out = append(out, Endpoint{
			Name:     s.Name,
			Address:  s.Address,
			Enabled:  true,
			Status:   string(EndpointUnknown),
			Priority: s.Priority,
		})
	}
	return out
}

func timePtr(t time.Time) *time.Time { return &t }
