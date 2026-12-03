package common

import (
	"testing"

	"github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	"github.com/skupperproject/skupper/pkg/nonkube/api"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestSiteStateValidator_Validate(t *testing.T) {
	tests := []struct {
		info          string
		siteState     *api.SiteState
		currentState  *api.SiteState
		valid         bool
		errorContains string
	}{
		{
			info: "invalid-site-name",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Name = "bad_name"
			}),
			valid:         false,
			errorContains: "invalid site name:",
		},
		{
			info: "invalid-site-edge-with-ha",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Edge = true
				siteState.Site.Spec.HA = true
			}),
			valid:         false,
			errorContains: "edge sites cannot have HA enabled",
		},
		{
			info: "invalid-site-dedicated-mode-edge-with-ha",
			siteState: customize(func(siteState *api.SiteState) {
				mode := v2alpha1.SiteModeDedicated
				siteState.Site.Spec.Mode = &mode
				siteState.Site.Spec.Edge = true
				siteState.Site.Spec.HA = true
			}),
			valid:         false,
			errorContains: "edge sites cannot have HA enabled",
		},
		{
			info: "valid-site-edge-without-ha",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Edge = true
			}),
			valid: true,
		},
		{
			info: "valid-site-dedicated-mode-edge-without-ha",
			siteState: customize(func(siteState *api.SiteState) {
				mode := v2alpha1.SiteModeDedicated
				siteState.Site.Spec.Mode = &mode
				siteState.Site.Spec.Edge = true
			}),
			valid: true,
		},
		{
			info: "valid-site-ha-without-edge",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.HA = true
			}),
			valid: true,
		},
		{
			info: "valid-site-mode-dedicated",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteModeDedicated)
			}),
			valid: true,
		},
		{
			info: "valid-site-mode-transit",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteModeTransit)
			}),
			valid: true,
		},
		{
			info: "valid-site-mode-shared",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteModeShared)
			}),
			valid: true,
		},
		{
			info: "invalid-site-mode-unknown",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteMode("unknown"))
			}),
			valid:         false,
			errorContains: `invalid spec.mode "unknown" (allowed values: [dedicated transit shared])`,
		},
		{
			info: "invalid-site-mode-empty",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteMode(""))
			}),
			valid:         false,
			errorContains: `invalid spec.mode "" (allowed values: [dedicated transit shared])`,
		},
		{
			info: "invalid-site-mode-unknown-with-edge",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteMode("dedicatedEdge"))
				siteState.Site.Spec.Edge = true
			}),
			valid:         false,
			errorContains: `invalid spec.mode "dedicatedEdge" (allowed values: [dedicated transit shared])`,
		},
		{
			info: "invalid-site-edge-with-transit-mode",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteModeTransit)
				siteState.Site.Spec.Edge = true
			}),
			valid:         false,
			errorContains: "spec.edge is only allowed when spec.mode is unset or 'dedicated'",
		},
		{
			info: "invalid-site-edge-with-shared-mode",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteModeShared)
				siteState.Site.Spec.Edge = true
			}),
			valid:         false,
			errorContains: "spec.edge is only allowed when spec.mode is unset or 'dedicated'",
		},
		{
			info: "invalid-site-mode-set-on-reload",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteModeDedicated)
			}),
			currentState:  fakeSiteState(),
			valid:         false,
			errorContains: "spec.mode is immutable",
		},
		{
			info: "invalid-site-mode-changed-on-reload",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteModeTransit)
			}),
			currentState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteModeDedicated)
			}),
			valid:         false,
			errorContains: "spec.mode is immutable",
		},
		{
			info:      "invalid-site-mode-cleared-on-reload",
			siteState: fakeSiteState(),
			currentState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteModeDedicated)
			}),
			valid:         false,
			errorContains: "spec.mode is immutable",
		},
		{
			info: "valid-site-mode-unchanged-on-reload",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteModeTransit)
			}),
			currentState: customize(func(siteState *api.SiteState) {
				siteState.Site.Spec.Mode = siteModePtr(v2alpha1.SiteModeTransit)
			}),
			valid: true,
		},
		{
			info:         "valid-site-mode-unset-unchanged-on-reload",
			siteState:    fakeSiteState(),
			currentState: fakeSiteState(),
			valid:        true,
		},
		{
			info: "invalid-link-access-name",
			siteState: customize(func(siteState *api.SiteState) {
				for _, la := range siteState.RouterAccesses {
					la.Name = "bad_name"
					break
				}
			}),
			valid:         false,
			errorContains: "invalid router access name:",
		},
		{
			info: "invalid-link-access-tlsCredentials-required",
			siteState: customize(func(siteState *api.SiteState) {
				for _, la := range siteState.RouterAccesses {
					la.Spec.TlsCredentials = ""
					break
				}
			}),
			valid: true,
		},
		{
			info: "invalid-link-access-tlsCredentials-bad-name",
			siteState: customize(func(siteState *api.SiteState) {
				for _, la := range siteState.RouterAccesses {
					la.Spec.TlsCredentials = "bad_name"
					break
				}
			}),
			valid:         false,
			errorContains: "invalid router access tls credentials:",
		},
		{
			info: "invalid-link-access-roles-required",
			siteState: customize(func(siteState *api.SiteState) {
				for _, la := range siteState.RouterAccesses {
					la.Spec.Roles = make([]v2alpha1.RouterAccessRole, 0)
					break
				}
			}),
			valid:         false,
			errorContains: "invalid router access: link-access-one - roles are required",
		},
		{
			info: "invalid-link-access-roles-invalid-role",
			siteState: customize(func(siteState *api.SiteState) {
				for _, la := range siteState.RouterAccesses {
					la.Spec.Roles[0].Name = "bad-role"
					break
				}
			}),
			valid:         false,
			errorContains: "invalid role: ",
		},
		{
			info: "invalid-links-no-secrets",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Secrets = make(map[string]*corev1.Secret)
			}),
			valid:         false,
			errorContains: "no secrets found",
		},
		{
			info: "invalid-links-name",
			siteState: customize(func(siteState *api.SiteState) {
				for _, link := range siteState.Links {
					link.Name = "bad_name"
					break
				}
			}),
			valid:         false,
			errorContains: "invalid link name: ",
		},
		{
			info: "invalid-links-secret-not-found",
			siteState: customize(func(siteState *api.SiteState) {
				for _, link := range siteState.Links {
					link.Spec.TlsCredentials = "invalid"
					break
				}
			}),
			valid:         false,
			errorContains: "secret \"invalid\" not found",
		},
		{
			info: "invalid-listener-name",
			siteState: customize(func(siteState *api.SiteState) {
				for _, listener := range siteState.Listeners {
					listener.Name = "bad_name"
				}
			}),
			valid:         false,
			errorContains: "invalid listener name: ",
		},
		{
			info: "invalid-listener-host",
			siteState: customize(func(siteState *api.SiteState) {
				for _, listener := range siteState.Listeners {
					listener.Spec.Host = ""
				}
			}),
			valid:         false,
			errorContains: "host and port are required",
		},
		{
			info: "invalid-listener-host",
			siteState: customize(func(siteState *api.SiteState) {
				for _, listener := range siteState.Listeners {
					listener.Spec.Host = "1.2.3.4"
					listener.Spec.Port = 0
				}
			}),
			valid:         false,
			errorContains: "host and port are required",
		},
		{
			info: "invalid-listener-host-invalid-ip",
			siteState: customize(func(siteState *api.SiteState) {
				for _, listener := range siteState.Listeners {
					listener.Spec.Host = "invalid_hostname"
				}
			}),
			valid:         false,
			errorContains: "invalid listener host: ",
		},
		{
			info: "invalid-listener-port-already-mapped",
			siteState: customize(func(siteState *api.SiteState) {
				for _, listener := range siteState.Listeners {
					listener.Spec.Host = "1.2.3.4"
				}
			}),
			valid:         false,
			errorContains: "is already mapped for host",
		},
		{
			info: "invalid-connector-name",
			siteState: customize(func(siteState *api.SiteState) {
				for _, connector := range siteState.Connectors {
					connector.Name = "bad_name"
				}
			}),
			valid:         false,
			errorContains: "invalid connector name: ",
		},
		{
			info: "invalid-connector-host",
			siteState: customize(func(siteState *api.SiteState) {
				for _, connector := range siteState.Connectors {
					connector.Spec.Host = ""
				}
			}),
			valid:         false,
			errorContains: "host and port are required",
		},
		{
			info: "invalid-connector-host",
			siteState: customize(func(siteState *api.SiteState) {
				for _, connector := range siteState.Connectors {
					connector.Spec.Host = "1.2.3.4"
					connector.Spec.Port = 0
				}
			}),
			valid:         false,
			errorContains: "host and port are required",
		},
		{
			info: "invalid-connector-host-invalid-ip",
			siteState: customize(func(siteState *api.SiteState) {
				for _, connector := range siteState.Connectors {
					connector.Spec.Host = "invalid_hostname"
				}
			}),
			valid:         false,
			errorContains: "invalid connector host: ",
		},
		{
			info: "invalid-claim-name",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Claims["bad_name"] = &v2alpha1.AccessToken{
					TypeMeta: metav1.TypeMeta{
						Kind:       "Claim",
						APIVersion: v2alpha1.SchemeGroupVersion.String(),
					},
					ObjectMeta: metav1.ObjectMeta{
						Name: "bad_name",
					},
				}
			}),
			valid:         false,
			errorContains: "invalid access token name: ",
		},
		{
			info: "invalid-grant-name",
			siteState: customize(func(siteState *api.SiteState) {
				siteState.Grants["bad_name"] = &v2alpha1.AccessGrant{
					TypeMeta: metav1.TypeMeta{
						Kind:       "Grant",
						APIVersion: v2alpha1.SchemeGroupVersion.String(),
					},
					ObjectMeta: metav1.ObjectMeta{
						Name: "bad_name",
					},
				}
			}),
			valid:         false,
			errorContains: "invalid grant name: ",
		},
		{
			info: "invalid-multikeylistener-name",
			siteState: customize(func(siteState *api.SiteState) {
				for _, mkl := range siteState.MultiKeyListeners {
					mkl.Name = "bad_name"
				}
			}),
			valid:         false,
			errorContains: "invalid multikeylistener name:",
		},
		{
			info: "invalid-multikeylistener-missing-host",
			siteState: customize(func(siteState *api.SiteState) {
				for _, mkl := range siteState.MultiKeyListeners {
					mkl.Spec.Host = ""
				}
			}),
			valid:         false,
			errorContains: "host and port are required",
		},
		{
			info: "invalid-multikeylistener-missing-port",
			siteState: customize(func(siteState *api.SiteState) {
				for _, mkl := range siteState.MultiKeyListeners {
					mkl.Spec.Port = 0
				}
			}),
			valid:         false,
			errorContains: "host and port are required",
		},
		{
			info: "invalid-multikeylistener-missing-strategy",
			siteState: customize(func(siteState *api.SiteState) {
				for _, mkl := range siteState.MultiKeyListeners {
					mkl.Spec.Strategy.Priority = nil
					mkl.Spec.Strategy.Weighted = nil
				}
			}),
			valid:         false,
			errorContains: "either strategy.priority or strategy.weighted is required",
		},
		{
			info: "invalid-multikeylistener-too-many-strategies",
			siteState: customize(func(siteState *api.SiteState) {
				for _, mkl := range siteState.MultiKeyListeners {
					mkl.Spec.Strategy.Priority = &v2alpha1.PriorityStrategySpec{}
					mkl.Spec.Strategy.Weighted = &v2alpha1.WeightedStrategySpec{}
				}
			}),
			valid:         false,
			errorContains: "only one of strategy.priority or strategy.weighted must be defined",
		},
		{
			info: "invalid-multikeylistener-empty-routing-keys",
			siteState: customize(func(siteState *api.SiteState) {
				for _, mkl := range siteState.MultiKeyListeners {
					if mkl.Spec.Strategy.Priority != nil {
						mkl.Spec.Strategy.Priority.RoutingKeys = []string{}
					}
					if mkl.Spec.Strategy.Weighted != nil {
						mkl.Spec.Strategy.Weighted.RoutingKeys = map[string]uint{}
					}
				}
			}),
			valid:         false,
			errorContains: "routingKeys must not be empty",
		},
		{
			info: "invalid-multikeylistener-zero-weight",
			siteState: customize(func(siteState *api.SiteState) {
				for _, mkl := range siteState.MultiKeyListeners {
					if mkl.Spec.Strategy.Weighted != nil {
						for key := range mkl.Spec.Strategy.Weighted.RoutingKeys {
							mkl.Spec.Strategy.Weighted.RoutingKeys[key] = 0
						}
					}
				}
			}),
			valid:         false,
			errorContains: "weight value must be positive",
		},
		{
			info:      "invalid-multikeylistener-strategy-modified",
			siteState: fakeSiteState(),
			currentState: customize(func(siteState *api.SiteState) {
				siteState.MultiKeyListeners["mkl-one"], siteState.MultiKeyListeners["mkl-two"] = siteState.MultiKeyListeners["mkl-two"], siteState.MultiKeyListeners["mkl-one"]
			}),
			valid:         false,
			errorContains: "strategy cannot be changed",
		},
		{
			info: "invalid-multikeylistener-port-conflict-with-listener",
			siteState: customize(func(siteState *api.SiteState) {
				for _, mkl := range siteState.MultiKeyListeners {
					mkl.Spec.Host = "10.0.0.1"
					mkl.Spec.Port = 1234
				}
			}),
			valid:         false,
			errorContains: "is already mapped for host",
		},
		{
			info: "invalid-link-proxy-secret-not-found",
			siteState: customize(func(siteState *api.SiteState) {
				for _, link := range siteState.Links {
					link.Spec.Settings = map[string]string{
						"proxy-configuration": "nonexistent-proxy",
					}
					break
				}
			}),
			valid:         false,
			errorContains: "proxy secret \"nonexistent-proxy\" not found",
		},
		{
			info:      "valid-site-state",
			siteState: fakeSiteState(),
			valid:     true,
		},
	}
	validator := &SiteStateValidator{}
	for _, test := range tests {
		t.Run(test.info, func(t *testing.T) {
			err := validator.Validate(test.siteState, test.currentState)
			assert.Equal(t, err == nil, test.valid, err)
			if !test.valid {
				assert.ErrorContains(t, err, test.errorContains)
			}
		})
	}
}

func customize(fn func(siteState *api.SiteState)) *api.SiteState {
	siteState := fakeSiteState()
	fn(siteState)
	return siteState
}

func siteModePtr(mode v2alpha1.SiteMode) *v2alpha1.SiteMode {
	return &mode
}
