package collector

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/skupperproject/skupper/pkg/vanflow/eventsource"
	"github.com/skupperproject/skupper/pkg/vanflow/session"
	"github.com/skupperproject/skupper/pkg/vanflow/store"
	"gotest.tools/v3/assert"
)

func gatherMetricValue(t *testing.T, reg *prometheus.Registry, name string, match map[string]string) (float64, bool) {
	t.Helper()
	families, err := reg.Gather()
	assert.NilError(t, err)
	for _, fam := range families {
		if fam.GetName() != name {
			continue
		}
		for _, m := range fam.GetMetric() {
			if labelsMatch(m.GetLabel(), match) {
				if m.Gauge != nil {
					return m.Gauge.GetValue(), true
				}
				if m.Counter != nil {
					return m.Counter.GetValue(), true
				}
				if m.Histogram != nil {
					return float64(m.Histogram.GetSampleCount()), true
				}
			}
		}
	}
	return 0, false
}

func labelsMatch(pairs []*dto.LabelPair, want map[string]string) bool {
	got := make(map[string]string, len(pairs))
	for _, p := range pairs {
		got[p.GetName()] = p.GetValue()
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

func TestDiscoveryHandlerFlush(t *testing.T) {
	testCases := []struct {
		Name        string
		CancelAfter time.Duration
		ExpectFlush bool
	}{
		{Name: "no message before timeout", CancelAfter: time.Second * 20, ExpectFlush: true},
		{Name: "cancelled before timeout", CancelAfter: time.Second, ExpectFlush: false},
	}
	for _, tc := range testCases {
		t.Run(tc.Name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tlog := slog.New(slog.NewTextHandler(io.Discard, nil))
				factory := session.NewMockContainerFactory()
				c := New(tlog, factory, prometheus.NewRegistry(), time.Minute, nil)

				source := eventsource.Info{
					ID:      "silent",
					Type:    "CONTROLLER",
					Address: "mc/sfe.silent",
					Direct:  "sfe.silent",
				}
				flushes := factory.Create().NewReceiver(source.Direct, session.ReceiverOptions{})
				assert.Assert(t, c.discovery.Add(source))

				ctx, cancel := context.WithTimeout(t.Context(), tc.CancelAfter)
				defer cancel()
				c.discoveryHandler(ctx)(source)

				recvCtx, recvCancel := context.WithTimeout(t.Context(), time.Second*15)
				defer recvCancel()
				msg, err := flushes.Next(recvCtx)
				if !tc.ExpectFlush {
					assert.ErrorIs(t, err, context.DeadlineExceeded)
					return
				}
				assert.NilError(t, err)
				assert.Equal(t, *msg.Properties.Subject, "FLUSH")
			})
		})
	}
}

func TestPruneIdleFlowMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := prometheus.NewRegistry()
		m := register(reg)

		assert.Equal(t, m.pruneFlowMetrics(0), 0)
		assert.Equal(t, (metrics{}).pruneFlowMetrics(time.Minute), 0)

		idle := labelSet{
			SourceSiteID:        "site-a",
			DestSiteID:          "site-b",
			SourceSiteName:      "a",
			DestSiteName:        "b",
			SourceComponentID:   "pg-a",
			DestComponentID:     "pg-b",
			SourceComponentName: "clients",
			DestComponentName:   "servers",
			RoutingKey:          "svc-a",
			Protocol:            "tcp",
			SourceProcess:       "site-client-10.0.0.1-a",
			DestProcess:         "site-server-10.0.0.2-b",
		}
		active := idle
		active.SourceProcess = "site-client-10.0.0.9-a"

		tmIdle := m.transportFor(idle)
		tmIdle.opened.Inc()
		tmIdle.closed.Inc()
		tmIdle.sent.Add(100)
		tmIdle.received.Add(200)
		tmIdle.latency.Observe(0.05)
		tmIdle.latencyLegacy.Observe(500)
		tmIdle.latencyLegacyReverse.Observe(600)
		m.appFor(idle).requests.With(prometheus.Labels{"method": "GET", "code": "2xx"}).Inc()

		tmActive := m.transportFor(active)
		tmActive.opened.Inc()
		m.appFor(active).requests.With(prometheus.Labels{"method": "GET", "code": "2xx"}).Inc()

		time.Sleep(40 * time.Minute)
		m.transportFor(active).sent.Add(50)
		m.appFor(active).requests.With(prometheus.Labels{"method": "POST", "code": "2xx"}).Inc()

		time.Sleep(30 * time.Minute)
		pruned := m.pruneFlowMetrics(time.Hour)
		assert.Equal(t, pruned, 2)

		_, ok := gatherMetricValue(t, reg, "skupper_connections_opened_total", map[string]string{"source_process_name": idle.SourceProcess})
		assert.Assert(t, !ok)
		_, ok = gatherMetricValue(t, reg, "skupper_internal_latency_seconds", map[string]string{"source_process_name": idle.SourceProcess})
		assert.Assert(t, !ok)
		_, ok = gatherMetricValue(t, reg, "legacy_flow_latency_microseconds", map[string]string{"source_process_name": idle.SourceProcess, "direction": "incoming"})
		assert.Assert(t, !ok)
		_, ok = gatherMetricValue(t, reg, "legacy_flow_latency_microseconds", map[string]string{"dest_process_name": idle.SourceProcess, "direction": "outgoing"})
		assert.Assert(t, !ok)
		_, ok = gatherMetricValue(t, reg, "skupper_requests_total", map[string]string{"source_process_name": idle.SourceProcess})
		assert.Assert(t, !ok)

		val, ok := gatherMetricValue(t, reg, "skupper_sent_bytes_total", map[string]string{"source_process_name": active.SourceProcess})
		assert.Assert(t, ok)
		assert.Equal(t, val, 50.0)
		val, ok = gatherMetricValue(t, reg, "skupper_requests_total", map[string]string{"source_process_name": active.SourceProcess, "method": "POST"})
		assert.Assert(t, ok)
		assert.Equal(t, val, 1.0)

		m.transportFor(idle).sent.Add(12)
		val, ok = gatherMetricValue(t, reg, "skupper_sent_bytes_total", map[string]string{"source_process_name": idle.SourceProcess})
		assert.Assert(t, ok)
		assert.Equal(t, val, 12.0)
	})
}

func TestConnectionManagerStopCancelsGoroutines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tlog := slog.New(slog.NewTextHandler(io.Discard, nil))
		reg := prometheus.NewRegistry()
		stor := store.NewSyncMapStore(store.SyncMapStoreConfig{})
		g := NewGraph(stor).(*graph)

		m := newConnectionmanager(context.Background(), tlog, store.SourceRef{ID: "r1:0", Version: "1"}, stor, g, register(reg), time.Minute)
		synctest.Wait()
		m.Stop()
	})
}

func TestRecordCleanupPrunesFlowMetricsAndForgottenSourceMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tlog := slog.New(slog.NewTextHandler(io.Discard, nil))
		factory := session.NewMockContainerFactory()
		reg := prometheus.NewRegistry()
		c := New(tlog, factory, reg, time.Minute, nil)
		c.SetFlowMetricsTTL(30 * time.Second)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- c.runRecordCleanup(ctx)()
		}()

		source := eventsource.Info{
			ID:      "r1:0",
			Type:    "ROUTER",
			Version: 1,
			Address: "mc/sfe.r1:0",
			Direct:  "sfe.r1:0",
		}
		assert.Assert(t, c.discovery.Add(source))
		c.discoveryHandler(ctx)(source)
		synctest.Wait()

		_, ok := gatherMetricValue(t, reg, "skupper_internal_pending_flows", map[string]string{"eventsource": "r1:0"})
		assert.Assert(t, ok)

		idle := labelSet{SourceSiteID: "s1", DestSiteID: "s2", SourceProcess: "ephemeral-1"}
		c.metrics.transportFor(idle).opened.Inc()

		c.handleForgotten(source)
		synctest.Wait()

		_, ok = gatherMetricValue(t, reg, "skupper_internal_pending_flows", map[string]string{"eventsource": "r1:0"})
		assert.Assert(t, !ok)
		_, ok = gatherMetricValue(t, reg, "skupper_internal_collector_job_seconds", map[string]string{"eventsource": "r1:0"})
		assert.Assert(t, !ok)

		time.Sleep(65 * time.Second)
		synctest.Wait()

		_, ok = gatherMetricValue(t, reg, "skupper_connections_opened_total", map[string]string{"source_process_name": "ephemeral-1"})
		assert.Assert(t, !ok)

		cancel()
		if err := <-done; err != nil {
			assert.ErrorIs(t, err, context.Canceled)
		}
	})
}
