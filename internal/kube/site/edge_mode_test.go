package site

import (
	"log/slog"
	"testing"

	"github.com/skupperproject/skupper/internal/qdr"
	sitepkg "github.com/skupperproject/skupper/internal/site"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	"gotest.tools/v3/assert"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func linkedSite(edge bool) (*Site, *qdr.RouterConfig) {
	definition := &skupperv2alpha1.Link{
		ObjectMeta: metav1.ObjectMeta{Name: "to-west"},
		Spec: skupperv2alpha1.LinkSpec{
			Endpoints: []skupperv2alpha1.Endpoint{
				{Name: string(qdr.RoleInterRouter), Host: "west.example", Port: "55671"},
				{Name: string(qdr.RoleEdge), Host: "west.example", Port: "45671"},
			},
		},
	}
	link := sitepkg.NewLink(definition.Name, SSL_PROFILE_PATH, nil)
	link.Update(definition)

	s := &Site{
		site: &skupperv2alpha1.Site{
			ObjectMeta: metav1.ObjectMeta{Name: "east", Namespace: "east"},
			Spec:       skupperv2alpha1.SiteSpec{Edge: edge},
		},
		links:  map[string]*sitepkg.Link{definition.Name: link},
		logger: slog.Default(),
	}
	config := qdr.InitialConfig("east-${HOSTNAME}", "east", "test", edge, 3)
	link.Apply(&config)
	return s, &config
}

func TestSiteApplyUpdatesConnectorWhenEdgeChanges(t *testing.T) {
	t.Run("interior to edge", func(t *testing.T) {
		s, config := linkedSite(false)
		assert.Equal(t, config.Connectors["to-west"].Role, qdr.Role(qdr.RoleInterRouter))
		assert.Equal(t, config.Connectors["to-west"].Port, "55671")

		s.site.Spec.Edge = true
		assert.Assert(t, s.Apply(config))

		assert.Equal(t, config.Metadata.Mode, qdr.Mode(qdr.ModeEdge))
		assert.Equal(t, config.Connectors["to-west"].Role, qdr.Role(qdr.RoleEdge))
		assert.Equal(t, config.Connectors["to-west"].Host, "west.example")
		assert.Equal(t, config.Connectors["to-west"].Port, "45671")
	})

	t.Run("edge to interior", func(t *testing.T) {
		s, config := linkedSite(true)
		assert.Equal(t, config.Connectors["to-west"].Role, qdr.Role(qdr.RoleEdge))
		assert.Equal(t, config.Connectors["to-west"].Port, "45671")

		s.site.Spec.Edge = false
		assert.Assert(t, s.Apply(config))

		assert.Equal(t, config.Metadata.Mode, qdr.Mode(qdr.ModeInterior))
		assert.Equal(t, config.Connectors["to-west"].Role, qdr.Role(qdr.RoleInterRouter))
		assert.Equal(t, config.Connectors["to-west"].Port, "55671")
	})
}
