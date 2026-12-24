package api

import (
	"fmt"
	"html/template"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/kaitou-1412/ingest-and-merge-service/internal/store"
)

var page = template.Must(template.New("status").Parse(`<!DOCTYPE html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Ingest status</title><style>
:root{color-scheme:light dark}
body{font:16px/1.5 system-ui,sans-serif;max-width:960px;margin:2rem auto;padding:0 1rem}
dl{display:grid;grid-template-columns:repeat(auto-fit,minmax(150px,1fr));gap:1rem}
dl div{border:1px solid #8886;border-radius:8px;padding:.75rem}
dt{font-size:.85rem;opacity:.75}dd{margin:0;font-size:1.6rem;font-weight:600}
.scroll{overflow-x:auto}table{border-collapse:collapse;width:100%}
th,td{padding:.4rem .6rem;text-align:right;border-bottom:1px solid #8884;white-space:nowrap}
th:nth-child(-n+3),td:nth-child(-n+3){text-align:left}
</style></head><body>
<h1>Ingest status: Lakeshore Health Partners Plan</h1>
<p>Synthetic data. This page shows counts only; member records need a session.</p>
{{if .Ready}}<dl>
<div><dt>Source IDs</dt><dd>{{.C.SourceIDs}}</dd></div>
<div><dt>Golden members</dt><dd>{{.C.GoldenMembers}}</dd></div>
<div><dt>People merged from duplicates</dt><dd>{{.C.MergedPeople}}</dd></div>
<div><dt>Opted out</dt><dd>{{.C.OptedOut}}</dd></div>
<div><dt>Gaps closed by claims</dt><dd>{{.C.GapsClosed}}</dd></div>
<div><dt>Claims</dt><dd>{{.C.Claims}}</dd></div>
<div><dt>Unassigned, need a care manager</dt><dd>{{.C.Unassigned}}</dd></div>
<div><dt>Stale, not in v2 yet</dt><dd>{{.C.Stale}}</dd></div>
<div><dt>Needs review</dt><dd>{{.C.Reviews}}</dd><small>{{.C.ReviewID}} ID mismatch · {{.C.ReviewStatus}} enrollment change</small></div>
<div><dt>Dead letters</dt><dd>{{.C.DeadLetters}}</dd></div>
</dl>
<h2>Source feed</h2>
<p>v2 is <strong>{{if .S.V2On}}on{{else}}off: worklists use v1 data; v2 opt-outs and deceased flags still apply{{end}}</strong>.</p>
{{if .S.Flips}}<ul>{{range .S.Flips}}<li>{{.At.UTC.Format "2006-01-02 15:04:05"}} UTC: turned {{if .V2On}}on{{else}}off{{end}} by {{.Role}} key</li>{{end}}</ul>{{else}}<p>The switch has never been used.</p>{{end}}
<h2>Latest runs</h2>
<div class="scroll"><table><thead><tr><th>Finished (UTC)</th><th>Kind</th><th>Status</th><th>Received</th><th>New</th>
<th>Duplicates</th><th>Rejected</th><th>Flagged</th><th>Golden changed</th><th>Golden total</th></tr></thead><tbody>
{{range .S.Runs}}<tr><td>{{.FinishedAt.UTC.Format "2006-01-02 15:04:05"}}</td><td>{{.Kind}}</td><td>{{.Status}}</td>
<td>{{.Received}}</td><td>{{.Inserted}}</td><td>{{.Duplicates}}</td><td>{{.Rejected}}</td><td>{{.Flagged}}</td>
<td>{{.GoldenChanged}}</td><td>{{.GoldenTotal}}</td></tr>{{end}}</tbody></table></div>
{{else}}<p>The service is starting. Refresh in a few seconds.</p>{{end}}
<p><a href="https://github.com/kaitou-1412/ingest-and-merge-service">API guide and demo keys</a></p>
</body></html>`))

func (s *Server) statusPage(w http.ResponseWriter, r *http.Request) {
	var v struct {
		Ready bool
		S     store.Status
		C     store.Counts
	}
	if st := s.store.Load(); st != nil {
		var err error
		if v.S, err = st.Status(r.Context(), PublicTenant); err != nil {
			s.fail(w, err)
			return
		}
		v.Ready, v.C = true, v.S.Counts
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	_ = page.Execute(w, v)
}

// metrics is a minimal Prometheus registry. Labels never carry tenant or member data.
type metrics struct {
	mu     sync.Mutex
	counts map[string]int
}

func (m *metrics) add(series string, n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.counts == nil {
		m.counts = map[string]int{}
	}
	m.counts[series] += n
}

func (m *metrics) request(route string, status int) {
	m.add(fmt.Sprintf("ims_http_requests_total{route=%q,status=\"%d\"}", route, status), 1)
}

func (m *metrics) ingest(r store.Run) {
	m.add(fmt.Sprintf("ims_ingest_runs_total{kind=%q,status=%q}", r.Kind, r.Status), 1)
	for result, n := range map[string]int{"inserted": r.Inserted, "duplicate": r.Duplicates, "rejected": r.Rejected} {
		m.add(fmt.Sprintf("ims_ingest_records_total{kind=%q,result=%q}", r.Kind, result), n)
	}
}

func (m *metrics) serve(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	last := ""
	for _, series := range slices.Sorted(maps.Keys(m.counts)) {
		if name, _, _ := strings.Cut(series, "{"); name != last {
			fmt.Fprintf(w, "# TYPE %s counter\n", name)
			last = name
		}
		fmt.Fprintf(w, "%s %d\n", series, m.counts[series])
	}
}
