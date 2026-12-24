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
	"github.com/skupperproject/skupper/pkg/vanflow"
	"github.com/skupperproject/skupper/pkg/vanflow/eventsource"
	"github.com/skupperproject/skupper/pkg/vanflow/session"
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

func TestPeriodicFlushRecoversStaleLink(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tlog := slog.New(slog.NewTextHandler(io.Discard, nil))
		factory := session.NewMockContainerFactory()
		reg := prometheus.NewRegistry()
		c := New(tlog, factory, reg, time.Minute, nil)
		c.SetResyncInterval(5 * time.Second)

		source := eventsource.Info{
			ID:      "r1:0",
			Type:    "ROUTER",
			Version: 1,
			Address: "mc/sfe.r1:0",
			Direct:  "sfe.r1:0",
		}
		peerCtr := factory.Create()
		flushes := peerCtr.NewReceiver(source.Direct, session.ReceiverOptions{})
		events := peerCtr.NewSender(source.Address, session.SenderOptions{})

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		done := make(chan error, 1)
		go func() {
			done <- c.Run(ctx)
		}()

		assert.Assert(t, c.discovery.Add(source))
		synctest.Wait()

		initialMsg := vanflow.RecordMessage{
			Records: []vanflow.Record{
				vanflow.SiteRecord{
					BaseRecord: vanflow.NewBase("site-1"),
					Name:       ptrTo("site-a"),
					Version:    ptrTo("2.3.0"),
				},
				vanflow.RouterRecord{
					BaseRecord: vanflow.NewBase("r1:0"),
					Parent:     ptrTo("site-1"),
					Mode:       ptrTo("interior"),
				},
				vanflow.LinkRecord{
					BaseRecord: vanflow.NewBase("r1:2"),
					Parent:     ptrTo("r1:0"),
					Role:       ptrTo("inter-router"),
					Status:     ptrTo("down"),
				},
			},
		}
		encodedInit, err := initialMsg.Encode()
		assert.NilError(t, err)
		assert.NilError(t, events.Send(ctx, encodedInit))

		firstFlush, err := flushes.Next(ctx)
		assert.NilError(t, err)
		assert.Equal(t, *firstFlush.Properties.Subject, "FLUSH")
		assert.NilError(t, flushes.Accept(ctx, firstFlush))

		synctest.Wait()
		downVal, ok := gatherMetricValue(t, reg, "skupper_site_links_total", map[string]string{
			"site_id": "site-1",
			"status":  "down",
		})
		assert.Assert(t, ok)
		assert.Equal(t, downVal, 1.0)

		periodicFlush, err := flushes.Next(ctx)
		assert.NilError(t, err)
		assert.Equal(t, *periodicFlush.Properties.Subject, "FLUSH")
		assert.NilError(t, flushes.Accept(ctx, periodicFlush))

		recoveredMsg := vanflow.RecordMessage{
			Records: []vanflow.Record{
				vanflow.LinkRecord{
					BaseRecord: vanflow.NewBase("r1:2"),
					Parent:     ptrTo("r1:0"),
					Role:       ptrTo("inter-router"),
					Status:     ptrTo("up"),
				},
			},
		}
		encodedRec, err := recoveredMsg.Encode()
		assert.NilError(t, err)
		assert.NilError(t, events.Send(ctx, encodedRec))
		synctest.Wait()

		downVal, ok = gatherMetricValue(t, reg, "skupper_site_links_total", map[string]string{
			"site_id": "site-1",
			"status":  "down",
		})
		assert.Assert(t, ok)
		assert.Equal(t, downVal, 0.0)

		upVal, ok := gatherMetricValue(t, reg, "skupper_site_links_total", map[string]string{
			"site_id": "site-1",
			"status":  "up",
		})
		assert.Assert(t, ok)
		assert.Equal(t, upVal, 1.0)

		cancel()
		if err := <-done; err != nil {
			assert.ErrorIs(t, err, context.Canceled)
		}
	})
}

func TestPeriodicFlushDisabledAndEdgeCases(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tlog := slog.New(slog.NewTextHandler(io.Discard, nil))
		factory := session.NewMockContainerFactory()
		c := New(tlog, factory, prometheus.NewRegistry(), time.Minute, nil)
		c.SetResyncInterval(0)

		assert.NilError(t, c.runPeriodicFlush(t.Context())())

		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		c.SetResyncInterval(time.Second)
		c.sources["s1"] = eventSource{client: eventsource.NewClient(c.session, eventsource.ClientOptions{
			Source: eventsource.Info{ID: "s1", Direct: "sfe.s1"},
		})}
		c.flushActiveSources(canceledCtx)

		c.sources["s2"] = eventSource{client: eventsource.NewClient(c.session, eventsource.ClientOptions{
			Source: eventsource.Info{ID: "s2", Direct: "sfe.s2"},
		})}
		rx2 := factory.Create().NewReceiver("sfe.s2", session.ReceiverOptions{})
		c.flushActiveSources(t.Context())
		msg, err := rx2.Next(t.Context())
		assert.NilError(t, err)
		assert.Equal(t, *msg.Properties.Subject, "FLUSH")
	})
}
