package store

import (
	"context"
	"fmt"
	"regexp"
	"time"
)

// Resource types of the ledger.
const (
	TypeComposition      = "composition"
	TypeManagedResource  = "managed-resource"
	SourceLedgerReader   = "ledger-reader" // the only writer identity of POST /v1/resources, /v1/observed and /v1/heartbeat
	SourceLedger         = "ledger"        // usage rows derived by showback itself from the ledger
	SourceRestoreClose   = "restore-close" // ledger rows ended by hack/restore/close-open-rows.sql after a restore (docs/restore.md)
	SourceCharge         = "charge"        // usage rows of a Charge, written by showback itself
	SourceGateway        = "gateway"       // the LLM usage writer (the sources of ddl/017 read it by this literal)
	SourceHostMeter      = "host-meter"    // the compute collector (ddl/017 reads it by this literal)
	DefaultOrg           = "default"
	MetricCompositionNew = "composition.created"
	MetricCompositionAct = "composition.active"
)

// ResourceRevision is one revision of a ledger resource: the state of the resource from RevisionStart until the next revision, or
// until EndedAt. Closing a resource is the same revision posted again with EndedAt set.
type ResourceRevision struct {
	Tenant           string            `json:"tenant"`
	Org              string            `json:"org,omitempty"`
	CompositionID    string            `json:"composition_id"`
	ResourceID       string            `json:"resource_id"`
	Type             string            `json:"type"`
	Blueprint        string            `json:"blueprint"`
	BlueprintVersion string            `json:"blueprint_version"`
	Metric           string            `json:"metric"`
	Attributes       map[string]string `json:"attributes"`
	Quantity         float64           `json:"quantity"`
	Unit             string            `json:"unit"`
	StartedAt        time.Time         `json:"started_at"`
	RevisionStart    time.Time         `json:"revision_start"`
	EndedAt          *time.Time        `json:"ended_at"`
	EndedEstimated   bool              `json:"ended_estimated"`
	// Tags are the tags of the resource's composition (a composition's own revision and each of its managed resources carry the same). A
	// change of tags alone is a new revision. See ValidateTags.
	Tags map[string]string `json:"tags,omitempty"`
}

var metricName = regexp.MustCompile(`^[a-z][a-z0-9_.-]*$`)

// Validate checks a revision and defaults its org.
func (r *ResourceRevision) Validate() error {
	switch {
	case r.Tenant == "":
		return fmt.Errorf("tenant is required")
	case r.ResourceID == "":
		return fmt.Errorf("resource_id is required")
	case r.Type != TypeComposition && r.Type != TypeManagedResource:
		return fmt.Errorf("type must be %q or %q", TypeComposition, TypeManagedResource)
	case r.Blueprint == "":
		return fmt.Errorf("blueprint is required")
	case r.Type == TypeComposition && r.Metric != "":
		return fmt.Errorf("metric must be empty for a composition")
	case r.Type == TypeManagedResource && !metricName.MatchString(r.Metric):
		return fmt.Errorf("metric is required for a managed-resource (lowercase letters, digits, '.', '_' and '-', starting with a letter)")
	case r.Type == TypeManagedResource && (r.Metric == MetricCompositionAct || r.Metric == MetricCompositionNew):
		return fmt.Errorf("metric %q is reserved for the composition's own lifecycle rows and cannot name a managed resource's metric", r.Metric)
	case r.Quantity < 0:
		return fmt.Errorf("quantity must be >= 0")
	case r.StartedAt.IsZero() || r.RevisionStart.IsZero():
		return fmt.Errorf("started_at and revision_start are required")
	case r.EndedAt != nil && r.EndedAt.Before(r.StartedAt):
		return fmt.Errorf("ended_at must not be before started_at")
	case r.EndedAt != nil && r.EndedAt.Before(r.RevisionStart):
		return fmt.Errorf("ended_at must not be before revision_start")
	}
	if err := ValidateTags(r.Tags); err != nil {
		return err
	}
	if r.Org == "" {
		r.Org = DefaultOrg
	}
	return nil
}

// InsertRevisions stores ledger revisions. Re-posting a revision (same key) replaces it; that is how a resource is closed.
func (s *Store) InsertRevisions(ctx context.Context, revs []ResourceRevision, source string) error {
	batch, err := s.conn.PrepareBatch(ctx, fmt.Sprintf(
		`INSERT INTO %s.resource_revisions (tenant, org, composition_id, resource_id, type, blueprint, blueprint_version, metric, attributes,
		 quantity, unit, started_at, ended_at, ended_estimated, revision_start, source, tags)`, s.db))
	if err != nil {
		return err
	}
	for _, r := range revs {
		attrs := r.Attributes
		if attrs == nil {
			attrs = map[string]string{}
		}
		tags := r.Tags
		if tags == nil {
			tags = map[string]string{}
		}
		var ended *time.Time
		if r.EndedAt != nil {
			t := r.EndedAt.UTC()
			ended = &t
		}
		est := uint8(0)
		if r.EndedEstimated {
			est = 1
		}
		if err := batch.Append(r.Tenant, r.Org, r.CompositionID, r.ResourceID, r.Type, r.Blueprint, r.BlueprintVersion, r.Metric, attrs,
			r.Quantity, r.Unit, r.StartedAt.UTC(), ended, est, r.RevisionStart.UTC(), source, tags); err != nil {
			return err
		}
	}
	return batch.Send()
}

// OpenRevisions returns, for a tenant, the newest revision of every resource that has not ended (ended_at null): what a reader diffs
// its snapshot against.
func (s *Store) OpenRevisions(ctx context.Context, tenant string) ([]ResourceRevision, error) {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT tenant, org, composition_id, resource_id, type, blueprint, blueprint_version, metric, attributes, quantity, unit,
		        started_at, ended_at, ended_estimated, revision_start, tags
		   FROM %s.resource_revisions FINAL
		  WHERE tenant = ?
		  ORDER BY type, resource_id, metric, revision_start`, s.db), tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	// Per resource and metric the newest revision decides (whatever composition it names: a resource that moves to a composition
	// supersedes its earlier revision): it is open when it has no end.
	type key struct{ resource, metric string }
	latest := map[key]ResourceRevision{}
	var order []key
	for rows.Next() {
		var r ResourceRevision
		var est uint8
		if err := rows.Scan(&r.Tenant, &r.Org, &r.CompositionID, &r.ResourceID, &r.Type, &r.Blueprint, &r.BlueprintVersion, &r.Metric,
			&r.Attributes, &r.Quantity, &r.Unit, &r.StartedAt, &r.EndedAt, &est, &r.RevisionStart, &r.Tags); err != nil {
			return nil, err
		}
		if len(r.Tags) == 0 {
			r.Tags = nil
		}
		r.EndedEstimated = est == 1
		k := key{r.ResourceID, r.Metric}
		if _, seen := latest[k]; !seen {
			order = append(order, k)
		}
		latest[k] = r // ordered by revision_start: the last one wins
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := []ResourceRevision{}
	for _, k := range order {
		if r := latest[k]; r.EndedAt == nil {
			out = append(out, r)
		}
	}
	return out, nil
}

// Feeds of the unattributed contract.
const (
	FeedCompute  = "compute"
	FeedExternal = "external"
	FeedLLM      = "llm"
)

// ValidFeed reports whether f is a feed.
func ValidFeed(f string) bool { return f == FeedCompute || f == FeedExternal || f == FeedLLM }

// Observed is one row of the denominator of the unattributed contract.
type Observed struct {
	Feed        string    `json:"feed"`
	Tenant      string    `json:"tenant"`
	Metric      string    `json:"metric"`
	WindowStart time.Time `json:"window_start"`
	WindowEnd   time.Time `json:"window_end"`
	Quantity    float64   `json:"quantity"`
	Unit        string    `json:"unit"`
	// PieceStart is where, inside [WindowStart, WindowEnd), the span this row covers starts. Absent (or equal to WindowStart): the
	// row covers the window as it always did. When two processes sampled disjoint spans of one window (a rollout hands the sampling
	// over), each posts its span with its own PieceStart and the rows of the window are SUMMED; a re-post of the same piece
	// replaces it. Quantity stays the integral over the span divided by the window length, so the sum is the window's value.
	PieceStart *time.Time `json:"piece_start,omitempty"`
}

// Validate checks an observed row.
func (o *Observed) Validate() error {
	switch {
	case !ValidFeed(o.Feed):
		return fmt.Errorf("feed must be compute, external or llm")
	case o.Tenant == "":
		return fmt.Errorf("tenant is required")
	case o.Metric == "":
		return fmt.Errorf("metric is required")
	case o.WindowStart.IsZero() || o.WindowEnd.IsZero():
		return fmt.Errorf("window_start and window_end are required")
	case !o.WindowEnd.After(o.WindowStart):
		return fmt.Errorf("window_end must be after window_start")
	case o.Quantity < 0:
		return fmt.Errorf("quantity must be >= 0")
	case o.PieceStart != nil && (o.PieceStart.Before(o.WindowStart) || !o.PieceStart.Before(o.WindowEnd)):
		return fmt.Errorf("piece_start must be inside the window")
	}
	return nil
}

// InsertObserved stores observed rows (the sorting key, which ends with the piece, makes a re-post of a piece a replacement).
func (s *Store) InsertObserved(ctx context.Context, rows []Observed, source string) error {
	batch, err := s.conn.PrepareBatch(ctx, fmt.Sprintf(
		"INSERT INTO %s.usage_observed (feed, tenant, metric, window_start, window_end, quantity, unit, source, piece_start)", s.db))
	if err != nil {
		return err
	}
	for _, o := range rows {
		// The epoch is "the piece that starts with its window" (what every row from before the column reads as), so a replay of a
		// whole window replaces the row it always replaced.
		piece := time.Unix(0, 0)
		if o.PieceStart != nil && o.PieceStart.After(o.WindowStart) {
			piece = *o.PieceStart
		}
		if err := batch.Append(o.Feed, o.Tenant, o.Metric, o.WindowStart.UTC(), o.WindowEnd.UTC(), o.Quantity, o.Unit, source, piece.UTC()); err != nil {
			return err
		}
	}
	return batch.Send()
}

// Heartbeat statuses.
const (
	HeartbeatOK            = "ok"
	HeartbeatNeverObserved = "never_observed"
)

var heartbeatStatuses = map[string]bool{
	HeartbeatOK: true, "unreachable": true, "unauthorized": true, "forbidden_kind": true, "no_credential": true, HeartbeatNeverObserved: true,
}

// Heartbeat is one report of a feed for a tenant. Only status ok advances the watermark.
type Heartbeat struct {
	Feed       string    `json:"feed"`
	Tenant     string    `json:"tenant"`
	ObservedAt time.Time `json:"observed_at"`
	Status     string    `json:"status"`
	Detail     string    `json:"detail,omitempty"`
}

// maxDetail bounds the free-text detail of a heartbeat (it ends up in a log line).
const maxDetail = 512

// Validate checks a heartbeat.
func (h *Heartbeat) Validate() error {
	switch {
	case !ValidFeed(h.Feed):
		return fmt.Errorf("feed must be compute, external or llm")
	case h.Tenant == "":
		return fmt.Errorf("tenant is required")
	case h.ObservedAt.IsZero():
		return fmt.Errorf("observed_at is required")
	case !heartbeatStatuses[h.Status]:
		return fmt.Errorf("status must be ok, unreachable, unauthorized, forbidden_kind, no_credential or never_observed")
	case len(h.Detail) > maxDetail:
		return fmt.Errorf("detail is longer than %d characters", maxDetail)
	}
	return nil
}

// FeedState is the freshness record of one feed of one tenant.
type FeedState struct {
	Feed           string
	Tenant         string
	LastObservedAt time.Time // the epoch when never observed
	LastWindowEnd  time.Time
	Status         string
	Detail         string
	FirstSeenAt    time.Time
	UpdatedAt      time.Time
	// Retired is set on read: the tenant is absent from the latest roster, so the feed is no longer expected to report. False when no
	// roster has ever been received.
	Retired bool
}

// Never reports whether the feed has never completed a snapshot.
func (f FeedState) Never() bool { return f.LastObservedAt.Unix() <= 0 }

func (s *Store) feedState(ctx context.Context, feed, tenant string) (FeedState, bool, error) {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT feed, tenant, last_observed_at, last_window_end, status, detail, first_seen_at, updated_at
		   FROM %s.feed_state FINAL WHERE feed = ? AND tenant = ?`, s.db), feed, tenant)
	if err != nil {
		return FeedState{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return FeedState{}, false, rows.Err()
	}
	var f FeedState
	if err := rows.Scan(&f.Feed, &f.Tenant, &f.LastObservedAt, &f.LastWindowEnd, &f.Status, &f.Detail, &f.FirstSeenAt, &f.UpdatedAt); err != nil {
		return FeedState{}, false, err
	}
	return f, true, nil
}

// RecordHeartbeat stores a heartbeat. Only status ok advances last_observed_at (and never backwards); any other status keeps the
// watermark it finds and records why the feed is not advancing.
func (s *Store) RecordHeartbeat(ctx context.Context, h Heartbeat) error {
	cur, found, err := s.feedState(ctx, h.Feed, h.Tenant)
	if err != nil {
		return err
	}
	next := cur
	next.Feed, next.Tenant = h.Feed, h.Tenant
	if !found {
		next.FirstSeenAt = time.Now().UTC()
		next.LastObservedAt = time.Unix(0, 0).UTC()
		next.LastWindowEnd = time.Unix(0, 0).UTC()
	}
	if h.Status == HeartbeatOK && h.ObservedAt.After(next.LastObservedAt) {
		next.LastObservedAt = h.ObservedAt.UTC()
	}
	next.Status, next.Detail = h.Status, h.Detail
	return s.writeFeedState(ctx, next)
}

func (s *Store) writeFeedState(ctx context.Context, f FeedState) error {
	return s.conn.Exec(ctx, fmt.Sprintf(
		`INSERT INTO %s.feed_state (feed, tenant, last_observed_at, last_window_end, status, detail, first_seen_at) VALUES (?, ?, ?, ?, ?, ?, ?)`, s.db),
		f.Feed, f.Tenant, f.LastObservedAt.UTC(), f.LastWindowEnd.UTC(), f.Status, f.Detail, f.FirstSeenAt.UTC())
}

// FeedStates lists every feed state.
func (s *Store) FeedStates(ctx context.Context) ([]FeedState, error) { return s.FeedStatesOf(ctx, "") }

// MaxRosterTenants bounds one roster.
const MaxRosterTenants = 10000

// Roster is the set of tenants the reader found alive in one complete listing.
type Roster struct {
	Tenants []string  `json:"tenants"`
	At      time.Time `json:"observed_at"`
}

// Validate checks a roster: the listing time is required, the tenant list must be present (an empty one is a complete listing of no
// tenant), and every name is non-empty and unique.
func (r *Roster) Validate() error {
	if r.At.IsZero() {
		return fmt.Errorf("observed_at is required")
	}
	if r.Tenants == nil {
		return fmt.Errorf("tenants is required (an empty list means no tenant is alive)")
	}
	if len(r.Tenants) > MaxRosterTenants {
		return fmt.Errorf("at most %d tenants", MaxRosterTenants)
	}
	seen := make(map[string]bool, len(r.Tenants))
	for _, t := range r.Tenants {
		if t == "" {
			return fmt.Errorf("a tenant name is empty")
		}
		if seen[t] {
			return fmt.Errorf("tenant %q is listed twice", t)
		}
		seen[t] = true
	}
	return nil
}

// RecordRoster stores the roster as the latest one, unless a newer one is already stored. Feed states and usage are not touched.
func (s *Store) RecordRoster(ctx context.Context, r Roster) error {
	return s.conn.Exec(ctx, fmt.Sprintf(`INSERT INTO %s.tenant_roster (id, tenants, roster_at) VALUES (1, ?, ?)`, s.db), r.Tenants, r.At.UTC())
}

// latestRoster returns the tenants of the latest roster; ok is false when no roster has ever been received.
func (s *Store) latestRoster(ctx context.Context) (alive map[string]bool, ok bool, err error) {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(`SELECT tenants FROM %s.tenant_roster FINAL`, s.db))
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, false, rows.Err()
	}
	var tenants []string
	if err := rows.Scan(&tenants); err != nil {
		return nil, false, err
	}
	alive = make(map[string]bool, len(tenants))
	for _, t := range tenants {
		alive[t] = true
	}
	return alive, true, rows.Err()
}

// FeedStatesOf lists the feed states of one tenant ("" = every tenant), each marked Retired when the latest roster does not list its tenant.
func (s *Store) FeedStatesOf(ctx context.Context, tenant string) ([]FeedState, error) {
	alive, haveRoster, err := s.latestRoster(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT feed, tenant, last_observed_at, last_window_end, status, detail, first_seen_at, updated_at
		   FROM %s.feed_state FINAL WHERE ? = '' OR tenant = ? ORDER BY feed, tenant`, s.db), tenant, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FeedState
	for rows.Next() {
		var f FeedState
		if err := rows.Scan(&f.Feed, &f.Tenant, &f.LastObservedAt, &f.LastWindowEnd, &f.Status, &f.Detail, &f.FirstSeenAt, &f.UpdatedAt); err != nil {
			return nil, err
		}
		f.Retired = haveRoster && !alive[f.Tenant]
		out = append(out, f)
	}
	return out, rows.Err()
}

// UnattributedRow is one non-zero line of the unattributed view.
type UnattributedRow struct {
	Feed         string
	Tenant       string
	Metric       string
	WindowStart  time.Time
	WindowEnd    time.Time
	Unit         string
	Observed     float64
	Attributed   float64
	Unattributed float64
}

// UnattributedEpsilon is the relative noise below which observed and attributed are the same number (counts are exact).
const UnattributedEpsilon = 1e-9

// Unattributed returns the lines of the unattributed view of the closed windows [from, to) where observed and attributed differ by more
// than float noise (relative UnattributedEpsilon of the larger, at least 1e-9 absolute).
func (s *Store) Unattributed(ctx context.Context, from, to time.Time) ([]UnattributedRow, error) {
	return s.UnattributedOf(ctx, "", from, to)
}

// UnattributedOf is Unattributed for one tenant ("" = every tenant).
func (s *Store) UnattributedOf(ctx context.Context, tenant string, from, to time.Time) ([]UnattributedRow, error) {
	rows, err := s.conn.Query(ctx, fmt.Sprintf(
		`SELECT feed, tenant, metric, window_start, window_end, unit, observed, attributed, unattributed
		   FROM %s.unattributed
		  WHERE window_start >= toDateTime64(?, 3, 'UTC') AND window_end <= toDateTime64(?, 3, 'UTC')
		    AND abs(unattributed) > ? * greatest(abs(observed), abs(attributed), 1)
		    AND (? = '' OR tenant = ?)
		  ORDER BY feed, tenant, metric, window_start`, s.db),
		from.UTC().Format(sumTime), to.UTC().Format(sumTime), UnattributedEpsilon, tenant, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnattributedRow
	for rows.Next() {
		var r UnattributedRow
		if err := rows.Scan(&r.Feed, &r.Tenant, &r.Metric, &r.WindowStart, &r.WindowEnd, &r.Unit, &r.Observed, &r.Attributed, &r.Unattributed); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// BuiltinSources are the usage source names showback itself gives a meaning to: the reserved ones it writes, the ledger reader, the
// gateway and host-meter writers, and DefaultSource. The set of sources is open (a third-party adapter names its own); this list is
// only what a typo in a writer's sources is compared against.
func BuiltinSources() []string {
	return []string{SourceGateway, SourceLedgerReader, SourceLedger, SourceRestoreClose, SourceCharge, SourceHostMeter, DefaultSource}
}
