package collector

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/skupperproject/skupper/pkg/vanflow/eventsource"
	"github.com/skupperproject/skupper/pkg/vanflow/session"
	"gotest.tools/v3/assert"
)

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
