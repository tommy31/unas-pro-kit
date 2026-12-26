package dashboard

import (
	"net/http"
	"time"

	"github.com/tommy31/unas-pro-kit/platform/server/internal/throughput"
	"github.com/tommy31/unas-pro-kit/platform/server/internal/web"
)

// Route is where Drive reads the figures of its dashboard.
const Route = web.DrivePrefix + "ext/metrics"

// Handler serves the figures of the dashboard over HTTP.
type Handler struct {
	Dashboard *Service
}

// Routes registers the route of the dashboard.
func (h Handler) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET "+Route, h.get)
}

// get answers GET /ext/metrics?range=1h|1d|1w. The range only chooses the
// throughput; without it the answer gives the last hour.
func (h Handler) get(w http.ResponseWriter, req *http.Request) {
	m := h.Dashboard
	span, err := throughput.RangeNamed(req.URL.Query().Get("range"))
	if err != nil {
		web.RespondError(w, req, err)
		return
	}
	hosts, err := m.hosts()
	if err != nil {
		web.InternalError(w, "read targets", err)
		return
	}
	space, err := m.space()
	if err != nil {
		web.InternalError(w, "read the space of the LUNs", err)
		return
	}
	m.mu.Lock()
	points := m.history[span.Name].Recent(m.now())
	m.mu.Unlock()
	web.WriteJSON(w, http.StatusOK, metricsJSON{
		Hosts:      hosts,
		Throughput: throughputJSON{Range: span.Name, IntervalSeconds: int(span.Bucket / time.Second), Points: points},
		Space:      space,
	})
}
