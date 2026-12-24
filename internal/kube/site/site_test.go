package site

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"testing"

	"github.com/skupperproject/skupper/internal/kube/certificates"
	fakeclient "github.com/skupperproject/skupper/internal/kube/client/fake"
	"github.com/skupperproject/skupper/internal/kube/securedaccess"
	"github.com/skupperproject/skupper/internal/kube/site/sizing"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	"github.com/skupperproject/skupper/internal/qdr"
	site1 "github.com/skupperproject/skupper/internal/site"
	"github.com/skupperproject/skupper/internal/version"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	skupperfake "github.com/skupperproject/skupper/pkg/generated/client/clientset/versioned/fake"
	"gotest.tools/v3/assert"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

func TestListenerAccessServiceCollision(t *testing.T) {
	for _, tc := range []struct {
		name      string
		siteFirst bool
	}{
		{name: "Site first", siteFirst: true},
		{name: "Access first"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := newSiteMocks("test", nil, nil, "", false)
			assert.NilError(t, err)
			ctx := context.Background()
			exposed := &ExposedPortSet{Host: "shared", Ports: map[string]Port{"listener": {Name: "listener", Port: 1234, TargetPort: 2345, Protocol: "TCP"}}}
			if tc.siteFirst {
				assert.NilError(t, s.Expose(exposed))
			}
			// Unstarted informers: observe copies API state into the Access caches.
			services := cache.NewSharedIndexInformer(&cache.ListWatch{}, &corev1.Service{}, 0, cache.Indexers{})
			accesses := cache.NewSharedIndexInformer(&cache.ListWatch{}, &skupperv2alpha1.SecuredAccess{}, 0, cache.Indexers{})
			certificates := cache.NewSharedIndexInformer(&cache.ListWatch{}, &skupperv2alpha1.Certificate{}, 0, cache.Indexers{})
			access := securedaccess.NewSecuredAccessManager(s.clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}}, nil)
			access.BindCaches(&securedaccess.ResourceCaches{
				Services:     watchers.NewResourceWatcher[*corev1.Service](nil, corev1.SchemeGroupVersion, services),
				Accesses:     watchers.NewResourceWatcher[*skupperv2alpha1.SecuredAccess](nil, skupperv2alpha1.SchemeGroupVersion, accesses),
				Certificates: watchers.NewResourceWatcher[*skupperv2alpha1.Certificate](nil, skupperv2alpha1.SchemeGroupVersion, certificates),
			})
			svcs := s.clients.GetKubeClient().CoreV1().Services("test")
			definitions := s.clients.GetSkupperClient().SkupperV2alpha1().SecuredAccesses("test")
			observe := func() {
				t.Helper()
				svcList, err := svcs.List(ctx, metav1.ListOptions{})
				assert.NilError(t, err)
				var observed []interface{}
				for i := range svcList.Items {
					observed = append(observed, &svcList.Items[i])
				}
				assert.NilError(t, services.GetStore().Replace(observed, ""))
				saList, err := definitions.List(ctx, metav1.ListOptions{})
				assert.NilError(t, err)
				observed = nil
				for i := range saList.Items {
					observed = append(observed, &saList.Items[i])
				}
				assert.NilError(t, accesses.GetStore().Replace(observed, ""))
			}
			reconcile := func() {
				t.Helper()
				for i := 0; i < 2; i++ {
					observe()
					assert.NilError(t, access.Handle(watchers.ResourceChange{Key: "test/shared"}))
				}
			}
			_, err = definitions.Create(ctx, &skupperv2alpha1.SecuredAccess{
				ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "test", UID: "access-uid"},
				Spec: skupperv2alpha1.SecuredAccessSpec{AccessType: "local", Selector: map[string]string{"app": "backend"},
					Ports: []skupperv2alpha1.SecuredAccessPort{{Name: "access", Port: 8080, TargetPort: 8181}}},
			}, metav1.CreateOptions{})
			assert.NilError(t, err)
			reconcile()
			sa, err := definitions.Get(ctx, "shared", metav1.GetOptions{})
			assert.NilError(t, err)
			if tc.siteFirst {
				assert.Equal(t, sa.Status.Message, `Service "shared" has conflicting ownership`)
			} else {
				assert.Assert(t, sa.IsReady())
			}
			before, err := svcs.Get(ctx, "shared", metav1.GetOptions{})
			assert.NilError(t, err)
			if tc.siteFirst {
				assert.Equal(t, before.OwnerReferences[0].Kind, "Site")
				assert.Equal(t, before.Spec.Ports[0].Port, int32(1234))
				assert.NilError(t, access.Delete("test", "shared"))
				reconcile()
			} else {
				assert.Equal(t, before.OwnerReferences[0].Kind, "SecuredAccess")
				assert.ErrorContains(t, s.Expose(exposed), "conflicting ownership")
				assert.NilError(t, s.Unexpose("shared"))
				// Even a copied generic listener marker cannot authorize deletion.
				before.Labels["internal.skupper.io/listener"] = "listener"
				before, err = svcs.Update(ctx, before, metav1.UpdateOptions{})
				assert.NilError(t, err)
				assert.NilError(t, s.Unexpose("shared"))
				assert.NilError(t, s.CheckListenerService(before))
			}
			after, err := svcs.Get(ctx, "shared", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.DeepEqual(t, after, before)
		})
	}
}

func TestStaleListenerServiceDeleteRetries(t *testing.T) {
	s, err := newSiteMocks("test", nil, nil, "", false)
	assert.NilError(t, err)
	ctx := context.Background()
	assert.NilError(t, s.Expose(&ExposedPortSet{Host: "stale", Ports: map[string]Port{"listener": {Name: "listener", Port: 8080, TargetPort: 8080, Protocol: "TCP"}}}))
	services := s.clients.GetKubeClient().CoreV1().Services("test")
	before, err := services.Get(ctx, "stale", metav1.GetOptions{})
	assert.NilError(t, err)
	denied := true
	s.clients.GetKubeClient().(*k8sfake.Clientset).PrependReactor("delete", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		if denied {
			return true, nil, errors.NewConflict(schema.GroupResource{Resource: "services"}, "stale", nil)
		}
		return false, nil, nil
	})
	assert.Assert(t, errors.IsConflict(s.CheckListenerService(before)))
	after, err := services.Get(ctx, "stale", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.DeepEqual(t, after, before)
	denied = false
	assert.NilError(t, s.CheckListenerService(after))
	_, err = services.Get(ctx, "stale", metav1.GetOptions{})
	assert.Assert(t, errors.IsNotFound(err))
	assert.NilError(t, s.CheckListenerService(after))
}

func TestListenerServiceLabelDrift(t *testing.T) {
	for _, owner := range []string{"current Site", "stale Site", "Access", "mixed", "unowned"} {
		t.Run(owner, func(t *testing.T) {
			s, err := newSiteMocks("test", nil, nil, "", false)
			assert.NilError(t, err)
			ctx := context.Background()
			exposed := &ExposedPortSet{Host: "drift", Ports: map[string]Port{"listener": {Name: "listener", Port: 8080, TargetPort: 8080, Protocol: "TCP"}}}
			assert.NilError(t, s.Expose(exposed))
			services := s.clients.GetKubeClient().CoreV1().Services("test")
			before, err := services.Get(ctx, "drift", metav1.GetOptions{})
			assert.NilError(t, err)
			before.UID = "service-uid" // Fake API does not allocate identity.
			delete(before.Labels, "internal.skupper.io/listener")
			switch owner {
			case "stale Site":
				before.OwnerReferences[0].UID = "previous-site-uid"
			case "Access":
				before.OwnerReferences[0].Kind = "SecuredAccess"
			case "mixed":
				before.OwnerReferences = append(before.OwnerReferences, metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "foreign", UID: "foreign-uid"})
			case "unowned":
				before.OwnerReferences = nil
			}
			before, err = services.Update(ctx, before, metav1.UpdateOptions{})
			assert.NilError(t, err)
			// Label-less resources must not be discovered/deleted as stale
			// listeners, even when the current Site owns them.
			assert.NilError(t, s.CheckListenerService(before))
			assert.NilError(t, s.Unexpose("drift"))
			retained, err := services.Get(ctx, "drift", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.DeepEqual(t, retained, before)
			exposed.Ports["listener"] = Port{Name: "listener", Port: 8081, TargetPort: 8080, Protocol: "TCP"}
			err = s.Expose(exposed)
			if owner == "current Site" {
				assert.NilError(t, err)
				after, err := services.Get(ctx, "drift", metav1.GetOptions{})
				assert.NilError(t, err)
				assert.Equal(t, after.UID, before.UID)
				assert.Equal(t, after.Labels["internal.skupper.io/listener"], "listener")
				assert.Equal(t, after.Spec.Ports[0].Port, int32(8081))
				assert.Equal(t, after.Spec.Ports[0].TargetPort.IntVal, int32(8080))
				assert.DeepEqual(t, after.OwnerReferences, before.OwnerReferences)
			} else {
				assert.ErrorContains(t, err, "conflicting ownership")
				// A copied label cannot authorize either deletion path.
				before.Labels["internal.skupper.io/listener"] = "listener"
				before, err = services.Update(ctx, before, metav1.UpdateOptions{})
				assert.NilError(t, err)
				assert.NilError(t, s.CheckListenerService(before))
				assert.NilError(t, s.Unexpose("drift"))
				after, err := services.Get(ctx, "drift", metav1.GetOptions{})
				assert.NilError(t, err)
				assert.DeepEqual(t, after, before)
			}
		})
	}
}

func TestSite_Recover(t *testing.T) {
	type args struct {
		site *skupperv2alpha1.Site
	}
	tests := []struct {
		name                string
		args                args
		wantErr             bool
		k8sObjects          []runtime.Object
		skupperObjects      []runtime.Object
		skupperErrorMessage string
	}{
		{
			name: "site inactive",
			args: args{
				site: &skupperv2alpha1.Site{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "siteInactive",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
				},
			},
			skupperErrorMessage: "NotFound",
			wantErr:             true,
		},
		{
			name: "site fail CA",
			args: args{
				site: &skupperv2alpha1.Site{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "site1",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
					Spec: skupperv2alpha1.SiteSpec{
						DefaultIssuer: "skupper-spec-issuer-ca",
						LinkAccess:    "loadbalancer",
					},
					Status: skupperv2alpha1.SiteStatus{
						DefaultIssuer: "skupper-status-issuer-ca",
					},
				},
			},
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.RouterAccess{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "Router1",
						Namespace: "test",
					},
				},
			},
			skupperErrorMessage: "NotFound",
			wantErr:             true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := newSiteMocks("test", tt.k8sObjects, tt.skupperObjects, tt.skupperErrorMessage, false)
			assert.Assert(t, err)
			if tt.name == "site fail CA" {
				s, err = newSiteMocks("test", tt.k8sObjects, tt.skupperObjects, "", false)
				assert.NilError(t, err)
				s.access = securedaccess.NewSecuredAccessManager(s.clients, &securedaccess.Config{DefaultAccessType: "loadbalancer", EnabledAccessTypes: []string{"loadbalancer"}}, nil)
				assert.NilError(t, createRouterConfigMock(s))
				s.clients.GetSkupperClient().(*skupperfake.Clientset).PrependReactor("create", "certificates", func(action k8stesting.Action) (bool, runtime.Object, error) {
					cert := action.(k8stesting.CreateAction).GetObject().(*skupperv2alpha1.Certificate)
					if cert.Name == "skupper-site-ca" {
						return true, nil, fmt.Errorf("site CA creation denied")
					}
					return false, nil, nil
				})
				assert.ErrorContains(t, s.StartRecovery(tt.args.site), "site CA creation denied")
				return
			}
			if err := s.StartRecovery(tt.args.site); (err != nil) != tt.wantErr {
				t.Errorf("Site.Reconcile() error = %v", err)
			}
		})
	}
}

func TestSite_migrateRouterDeploymentSelectors(t *testing.T) {
	legacySelector := &metav1.LabelSelector{MatchLabels: map[string]string{
		"skupper.io/component": "router",
	}}
	v220Selector := &metav1.LabelSelector{MatchLabels: map[string]string{
		"skupper.io/component": "router",
		"skupper.io/group":     "skupper-router",
	}}
	routerLabels := map[string]string{
		"skupper.io/component": "router",
		"skupper.io/type":      "site",
	}
	makeDeployment := func(name string, selector *metav1.LabelSelector, labels map[string]string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: "test",
				UID:       types.UID("uid-" + name),
				Labels:    labels,
			},
			Spec: appsv1.DeploymentSpec{Selector: selector},
		}
	}

	tests := []struct {
		name        string
		objects     []runtime.Object
		stillExists []string
		gone        []string
	}{
		{
			name:    "2.2.0 deployment is recreated",
			objects: []runtime.Object{makeDeployment("skupper-router", v220Selector, routerLabels)},
			gone:    []string{"skupper-router"},
		},
		{
			name:        "legacy deployment is left alone",
			objects:     []runtime.Object{makeDeployment("skupper-router", legacySelector, routerLabels)},
			stillExists: []string{"skupper-router"},
		},
		{
			name: "HA: only 2.2.0 deployments are deleted",
			objects: []runtime.Object{
				makeDeployment("skupper-router", v220Selector, routerLabels),
				makeDeployment("skupper-router-2", legacySelector, routerLabels),
			},
			stillExists: []string{"skupper-router-2"},
			gone:        []string{"skupper-router"},
		},
		{
			name: "unrelated deployment is ignored",
			objects: []runtime.Object{
				makeDeployment("not-a-router", v220Selector, map[string]string{"app": "other"}),
			},
			stillExists: []string{"not-a-router"},
		},
		{
			name: "no deployments yet is a no-op",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := newSiteMocks("test", tt.objects, nil, "", false)
			assert.NilError(t, err)

			err = s.migrateRouterDeploymentSelectors(context.Background(), s.site)
			assert.NilError(t, err)

			deployments := s.clients.GetKubeClient().AppsV1().Deployments("test")
			for _, name := range tt.stillExists {
				_, err := deployments.Get(context.Background(), name, metav1.GetOptions{})
				assert.NilError(t, err, "expected %s to still exist", name)
			}
			for _, name := range tt.gone {
				_, err := deployments.Get(context.Background(), name, metav1.GetOptions{})
				assert.Assert(t, errors.IsNotFound(err), "expected %s to be deleted, got err=%v", name, err)
			}
		})
	}
}

func TestSite_checkDefaultRouterAccess(t *testing.T) {
	type args struct {
		site *skupperv2alpha1.Site
	}
	tests := []struct {
		name                string
		args                args
		rtr                 *skupperv2alpha1.RouterAccess
		wantErr             bool
		wantLinkAccess      int
		k8sObjects          []runtime.Object
		skupperObjects      []runtime.Object
		skupperErrorMessage string
	}{
		{
			name: "no link access config",
			args: args{
				site: &skupperv2alpha1.Site{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "site1",
						Namespace: "test",
					},
				},
			},
			wantErr:        false,
			wantLinkAccess: 0,
		},
		{
			name: "default router config",
			args: args{
				site: &skupperv2alpha1.Site{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "site1",
						Namespace: "test",
					},
					Spec: skupperv2alpha1.SiteSpec{
						LinkAccess: "loadbalancer",
					},
				},
			},
			wantErr:        false,
			wantLinkAccess: 1,
		},
		{
			name: "default router config exists",
			args: args{
				site: &skupperv2alpha1.Site{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "site1",
						Namespace: "test",
					},
					Spec: skupperv2alpha1.SiteSpec{
						LinkAccess: "loadbalancer",
					},
				},
			},
			rtr: &skupperv2alpha1.RouterAccess{
				TypeMeta: metav1.TypeMeta{
					APIVersion: "skupper.io/v2alpha1",
					Kind:       "RouterAccess",
				},
				ObjectMeta: metav1.ObjectMeta{
					Name:      "skupper-router",
					Namespace: "test",
				},
				Spec: skupperv2alpha1.RouterAccessSpec{
					AccessType: "nodeport",
				},
			},
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.RouterAccess{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "skupper-router",
						Namespace: "test",
					},
				},
			},
			wantErr:        false,
			wantLinkAccess: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := newSiteMocks("test", tt.k8sObjects, tt.skupperObjects, tt.skupperErrorMessage, false)
			assert.Assert(t, err)

			if tt.rtr != nil {
				// test case when there is already a router linkAccess defined
				s.linkAccess["skupper-router"] = tt.rtr
			}

			if err = s.checkDefaultRouterAccess(context.TODO(), tt.args.site); (err != nil) != tt.wantErr {
				t.Errorf("Site.checkDefaultRouterAccess() error = %v, wantErr %v", err, tt.wantErr)
			}

			numLinkAccess := len(s.linkAccess)
			if tt.wantLinkAccess != numLinkAccess {
				t.Errorf("Site.checkDefaultRouterAccess() expected link access not found expected %d, found %d", tt.wantLinkAccess, numLinkAccess)
			} else if tt.wantLinkAccess != 0 {
				if s.linkAccess["skupper-router"].Spec.Issuer != "skupper-site-ca" {
					t.Errorf("Site.checkDefaultRouterAccess() incorrect default values found")
				}
			}
		})
	}
}

func TestSite_ExposeUnexpose(t *testing.T) {
	type args struct {
		exposed  *ExposedPortSet
		exposed2 *ExposedPortSet
	}
	tests := []struct {
		name                string
		args                args
		wantErr             bool
		k8sObjects          []runtime.Object
		skupperObjects      []runtime.Object
		skupperErrorMessage string
	}{
		{
			name: "no existing exposed ports",
			args: args{
				exposed: &ExposedPortSet{
					Host: "backend",
					Ports: map[string]Port{
						"port1": {
							Name:       "port1",
							Port:       1234,
							TargetPort: 7890,
							Protocol:   "TCP",
						},
					},
				},
				exposed2: &ExposedPortSet{
					Host: "backend",
					Ports: map[string]Port{
						"port1": {
							Name:       "port1",
							Port:       2222,
							TargetPort: 7890,
							Protocol:   "TCP",
						},
					},
				},
			},
			k8sObjects: []runtime.Object{
				&corev1.Service{
					TypeMeta: metav1.TypeMeta{
						APIVersion: "v1",
						Kind:       "Service",
					},
					ObjectMeta: metav1.ObjectMeta{
						Name: "backend",
					},
					Status: corev1.ServiceStatus{
						Conditions: []metav1.Condition{
							{
								Type:   "Configured",
								Status: "True",
							},
						},
					},
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := newSiteMocks("test", tt.k8sObjects, tt.skupperObjects, tt.skupperErrorMessage, false)
			assert.Assert(t, err)

			s.Expose(tt.args.exposed)

			// modify ports exposed
			s.Expose(tt.args.exposed2)

			s.Unexpose(tt.args.exposed.Host)

			//TBD errors are not returned and nothing stored in Site
			//if (err != nil) != tt.wantErr {
			//	t.Errorf("Site.ExposeUnexpose() error = %v, wantErr %v", err, tt.wantErr)
			//}
		})
	}
}
func TestSite_CheckListener(t *testing.T) {
	type args struct {
		name             string
		listener         *skupperv2alpha1.Listener
		svcExists        bool
		leadListenersIn  map[string]string
		leadListenersOut map[string]string
	}
	tests := []struct {
		name                string
		args                args
		wantErr             bool
		want                string
		wantListeners       uint
		k8sObjects          []runtime.Object
		skupperObjects      []runtime.Object
		skupperErrorMessage string
	}{
		{
			name: "no site",
			want: "not initialized",
			// code just silently ignores this failure
			wantErr:       false,
			wantListeners: 0,
		},
		{
			name: "one listener added",
			args: args{
				name: "listener1",
				listener: &skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener1",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend",
						Port:       8080,
						Type:       "tcp",
						Host:       "backend",
					},
				},
				svcExists:       false,
				leadListenersIn: map[string]string{},
				leadListenersOut: map[string]string{
					"listener1": "backend/8080",
				},
			},
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener1",
						Namespace: "test",
					},
				},
			},
			want:          "initialized",
			wantErr:       false,
			wantListeners: 1,
		},
		{
			name: "pre-existing service for listener added",
			args: args{
				name: "listener1",
				listener: &skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener1",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend",
						Port:       8080,
						Type:       "tcp",
						Host:       "backend",
					},
				},
				svcExists:        true,
				leadListenersIn:  map[string]string{},
				leadListenersOut: map[string]string{},
			},
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener1",
						Namespace: "test",
					},
				},
			},
			k8sObjects: []runtime.Object{
				&corev1.Service{
					TypeMeta: metav1.TypeMeta{
						APIVersion: "v1",
						Kind:       "Service",
					},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "backend",
						Namespace: "test",
					},
					Status: corev1.ServiceStatus{
						Conditions: []metav1.Condition{
							{
								Type:   "Configured",
								Status: "True",
							},
						},
					},
				},
			},
			want:          "not initialized",
			wantErr:       false,
			wantListeners: 0,
		},
		{
			name: "pre-existing listener with same host and same port added",
			args: args{
				name: "listener2",
				listener: &skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener2",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend-2",
						Port:       8080,
						Type:       "tcp",
						Host:       "backend",
					},
				},
				svcExists: false,
				leadListenersIn: map[string]string{
					"listener1": "backend/8080",
				},
				leadListenersOut: map[string]string{
					"listener1": "backend/8080",
				},
			},
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener1",
						Namespace: "test",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend-1",
						Port:       8080,
						Type:       "tcp",
						Host:       "backend",
					},
				},
				&skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener2",
						Namespace: "test",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend-2",
						Port:       8080,
						Type:       "tcp",
						Host:       "backend",
					},
				},
			},
			want:          "initialized",
			wantErr:       false,
			wantListeners: 0,
		},
		{
			name: "pre-existing listener with same host,  and different port added",
			args: args{
				name: "listener2",
				listener: &skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener2",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend-2",
						Port:       8081,
						Type:       "tcp",
						Host:       "backend",
					},
				},
				svcExists: false,
				leadListenersIn: map[string]string{
					"listener1": "backend/8080",
				},
				leadListenersOut: map[string]string{
					"listener1": "backend/8080",
					"listener2": "backend/8081",
				},
			},
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener1",
						Namespace: "test",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend-1",
						Port:       8080,
						Type:       "tcp",
						Host:       "backend",
					},
				},
				&skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener2",
						Namespace: "test",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend-2",
						Port:       8081,
						Type:       "tcp",
						Host:       "backend",
					},
				},
			},
			want:          "initialized",
			wantErr:       false,
			wantListeners: 1,
		},
		{
			name: "pre-existing listener with update to port no conflict",
			args: args{
				name: "listener1",
				listener: &skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener1",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend-1",
						Port:       8081,
						Type:       "tcp",
						Host:       "backend",
					},
				},
				svcExists: false,
				leadListenersIn: map[string]string{
					"listener1": "backend/8080",
					"listener2": "backend/8082",
				},
				leadListenersOut: map[string]string{
					"listener1": "backend/8081",
					"listener2": "backend/8082",
				},
			},
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener1",
						Namespace: "test",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend-1",
						Port:       8080,
						Type:       "tcp",
						Host:       "backend",
					},
				},
				&skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener2",
						Namespace: "test",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend-2",
						Port:       8082,
						Type:       "tcp",
						Host:       "backend",
					},
				},
			},
			want:          "initialized",
			wantErr:       false,
			wantListeners: 1,
		},
		{
			name: "pre-existing listener with update to port with conflict",
			args: args{
				name: "listener1",
				listener: &skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener1",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend-1",
						Port:       8080,
						Type:       "tcp",
						Host:       "backend",
					},
				},
				svcExists: false,
				leadListenersIn: map[string]string{
					"listener1": "backend/8081",
					"listener2": "backend/8080",
				},
				leadListenersOut: map[string]string{
					"listener2": "backend/8080",
				},
			},
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener1",
						Namespace: "test",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend-1",
						Port:       8081,
						Type:       "tcp",
						Host:       "backend",
					},
				},
				&skupperv2alpha1.Listener{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "listener2",
						Namespace: "test",
					},
					Spec: skupperv2alpha1.ListenerSpec{
						RoutingKey: "backend-2",
						Port:       8080,
						Type:       "tcp",
						Host:       "backend",
					},
				},
			},
			want:          "initialized",
			wantErr:       false,
			wantListeners: 0,
		},
		/* TBD updateListenerStatus if kube command err == nil it just
		   returns and doesn't update s.bindings.UpdateListener ???
			{
				name: "listener error",
				args: args{
					name: "listener1",
					listener: &skupperv2alpha1.Listener{
						ObjectMeta: v1.ObjectMeta{
							Name:      "listener1",
							Namespace: "test",
							UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
						},
						Spec: skupperv2alpha1.ListenerSpec{
							RoutingKey: "backend",
							Port:       8080,
							Type:       "tcp",
							Host:       "1.2.3.4",
						},
					},
				},
				want:                "initialized",
				wantErr:             false,
				wantListeners:       1,
				skupperErrorMessage: "NotFound",
			},
		*/
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := newSiteMocks("test", tt.k8sObjects, tt.skupperObjects, tt.skupperErrorMessage, false)
			assert.Assert(t, err)

			if tt.want == "initialized" {
				s.initialised = true
				err = createRouterConfigMock(s)
				assert.Assert(t, err)
			}
			s.leadListeners = tt.args.leadListenersIn

			if err := s.CheckListener(tt.args.name, tt.args.listener, tt.args.svcExists); (err != nil) != tt.wantErr {
				t.Errorf("Site.CheckListener() error = %v", err)
			}

			// check if listener is expected and has correct values
			listener := s.bindings.bindings.GetListener(tt.args.name)
			if tt.wantListeners != 0 {
				listenerConfigured := false
				if listener == nil {
					t.Errorf("Site.CheckListener() expected listener doesn't exist")
				} else {
					if listener.Spec.Port != tt.args.listener.Spec.Port {
						t.Errorf("Site.CheckListener() expected listener doesn't have correct values")
					}
					for _, condition := range listener.Status.Conditions {
						if condition.Type == "Configured" && condition.Status == "True" {
							listenerConfigured = true
						}
					}
					if listenerConfigured == false {
						t.Errorf("Site.CheckListener() listener not in expected configured state")
					}
				}
			} else if listener != nil {
				t.Errorf("Site.CheckListener() unexpected listener exists")
			}
			if !maps.Equal(s.leadListeners, tt.args.leadListenersOut) {
				t.Errorf("Site leadListeners not in expected state")
			}
		})
	}
}

// a host that cannot be used as the name of the service exposing it must be
// reported through the status of the listener, not just logged
func TestSite_CheckListenerWithInvalidHost(t *testing.T) {
	listener := &skupperv2alpha1.Listener{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "listener1",
			Namespace: "test",
		},
		Spec: skupperv2alpha1.ListenerSpec{
			RoutingKey: "backend",
			Port:       8080,
			Type:       "tcp",
			Host:       "{name}",
		},
	}
	s, err := newSiteMocks("test", nil, []runtime.Object{listener.DeepCopy()}, "", false)
	assert.Assert(t, err)
	s.initialised = true
	assert.Assert(t, createRouterConfigMock(s))

	assert.Assert(t, s.CheckListener(listener.Name, listener, false))

	condition := meta.FindStatusCondition(listener.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
	assert.Assert(t, condition != nil)
	assert.Equal(t, condition.Status, metav1.ConditionFalse)
	assert.Assert(t, strings.Contains(listener.Status.Message, "invalid host"), listener.Status.Message)
	assert.Equal(t, listener.Status.StatusType, skupperv2alpha1.StatusError)

	// no service should have been created for the invalid host
	_, err = s.clients.GetKubeClient().CoreV1().Services("test").Get(context.Background(), listener.Spec.Host, metav1.GetOptions{})
	assert.Assert(t, errors.IsNotFound(err))
}

func TestSite_CheckMultiKeyListenerWithInvalidHost(t *testing.T) {
	mkl := &skupperv2alpha1.MultiKeyListener{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "backend-tcp",
			Namespace: "test",
		},
		Spec: skupperv2alpha1.MultiKeyListenerSpec{
			Port: 8080,
			Host: "{name}",
			Strategy: skupperv2alpha1.MultiKeyListenerStrategy{
				Weighted: &skupperv2alpha1.WeightedStrategySpec{
					RoutingKeys: map[string]uint{"east-backend": 80},
				},
			},
		},
	}
	s, err := newSiteMocks("test", nil, []runtime.Object{mkl.DeepCopy()}, "", false)
	assert.Assert(t, err)
	s.initialised = true
	assert.Assert(t, createRouterConfigMock(s))

	assert.Assert(t, s.CheckMultiKeyListener(mkl.Name, mkl))

	condition := meta.FindStatusCondition(mkl.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
	assert.Assert(t, condition != nil)
	assert.Equal(t, condition.Status, metav1.ConditionFalse)
	assert.Assert(t, strings.Contains(mkl.Status.Message, "invalid host"), mkl.Status.Message)
	assert.Equal(t, mkl.Status.StatusType, skupperv2alpha1.StatusError)

	_, err = s.clients.GetKubeClient().CoreV1().Services("test").Get(context.Background(), mkl.Spec.Host, metav1.GetOptions{})
	assert.Assert(t, errors.IsNotFound(err))
}

func TestSite_CheckConnector(t *testing.T) {
	type args struct {
		name      string
		connector *skupperv2alpha1.Connector
	}
	tests := []struct {
		name                string
		args                args
		wantErr             bool
		want                string
		wantConnectors      uint
		wantConfigured      bool
		wantErrMessage      string
		k8sObjects          []runtime.Object
		skupperObjects      []runtime.Object
		skupperErrorMessage string
	}{
		{
			name: "no connector",
			// code just silently ignores this failure
			wantErr:        false,
			wantConnectors: 0,
		},
		{
			name: "one connector added",
			args: args{
				name: "connector1",
				connector: &skupperv2alpha1.Connector{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "connector1",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
					Spec: skupperv2alpha1.ConnectorSpec{
						RoutingKey: "backend",
						Port:       8080,
						Type:       "tcp",
						Host:       "1.2.3.4",
					},
				},
			},
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.Connector{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "connector1",
						Namespace: "test",
					},
				},
			},
			want:           "initialized",
			wantErr:        false,
			wantConnectors: 1,
			wantConfigured: true,
		},
		{
			name: "connector missing host and selector",
			args: args{
				name: "connector1",
				connector: &skupperv2alpha1.Connector{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "connector1",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
					Spec: skupperv2alpha1.ConnectorSpec{
						RoutingKey: "backend",
						Port:       8080,
						Type:       "tcp",
					},
				},
			},
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.Connector{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "connector1",
						Namespace: "test",
					},
				},
			},
			want:           "initialized",
			wantErr:        false,
			wantConnectors: 1,
			wantConfigured: false,
			wantErrMessage: "Connector must define a non-empty spec.host or spec.selector",
		},
		{
			name: "connector tls credentials secret not found",
			args: args{
				name: "connector1",
				connector: &skupperv2alpha1.Connector{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "connector1",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
					Spec: skupperv2alpha1.ConnectorSpec{
						RoutingKey:     "backend",
						Port:           8080,
						Type:           "tcp",
						Host:           "1.2.3.4",
						TlsCredentials: "my-tls",
					},
				},
			},
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.Connector{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "connector1",
						Namespace: "test",
					},
				},
			},
			want:           "initialized",
			wantErr:        false,
			wantConnectors: 1,
			wantConfigured: false,
			wantErrMessage: `TLS credentials secret "my-tls" not found`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := newSiteMocks("test", tt.k8sObjects, tt.skupperObjects, tt.skupperErrorMessage, false)
			assert.Assert(t, err)

			if tt.want == "initialized" {
				s.initialised = true
				err = createRouterConfigMock(s)
				assert.Assert(t, err)
			}

			if err := s.CheckConnector(tt.args.name, tt.args.connector); (err != nil) != tt.wantErr {
				t.Errorf("Site.Checkconnector() error = %v", err)
			}

			// check if connector is expected and has correct values
			connector := s.bindings.bindings.GetConnector(tt.args.name)
			if tt.wantConnectors != 0 {
				connectorConfigured := false
				var configuredMessage string
				if connector == nil {
					t.Errorf("Site.Checkconnector() expected connector doesn't exist")
				} else {
					if connector.Spec.Port != tt.args.connector.Spec.Port {
						t.Errorf("Site.Checkconnector() expected connector doesn't have correct values")
					}
					for _, condition := range connector.Status.Conditions {
						if condition.Type == "Configured" {
							connectorConfigured = condition.Status == "True"
							configuredMessage = condition.Message
						}
					}
					if connectorConfigured != tt.wantConfigured {
						t.Errorf("Site.CheckConnector() connector configured = %v, want %v", connectorConfigured, tt.wantConfigured)
					}
					if tt.wantErrMessage != "" && configuredMessage != tt.wantErrMessage {
						t.Errorf("Site.CheckConnector() configured message = %q, want %q", configuredMessage, tt.wantErrMessage)
					}
				}
			} else if connector != nil {
				t.Errorf("Site.Checkconnector() unexpected connector exists")
			}
		})
	}
}

func TestSite_CheckLink(t *testing.T) {
	type args struct {
		name       string
		linkconfig *skupperv2alpha1.Link
	}
	tests := []struct {
		name                string
		args                args
		wantErr             bool
		want                string
		wantLinks           int
		k8sObjects          []runtime.Object
		skupperObjects      []runtime.Object
		skupperErrorMessage string
	}{
		{
			name: "no link",
			args: args{
				name: "link1",
			},
			wantErr:   false,
			wantLinks: 0,
		},
		{
			name: "link - site not initialized",
			args: args{
				name: "link1",
				linkconfig: &skupperv2alpha1.Link{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "link1",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
					Spec: skupperv2alpha1.LinkSpec{
						Cost: 1,
						Endpoints: []skupperv2alpha1.Endpoint{
							{
								Name: string(qdr.RoleInterRouter),
								Host: "10.10.10.1",
								Port: "55671",
							},
						},
					},
				},
			},
			wantErr:   false,
			wantLinks: 1,
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.Link{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "link1",
						Namespace: "test",
					},
				},
			},
		},
		{
			name: "link - site initialized later",
			args: args{
				name: "link1",
				linkconfig: &skupperv2alpha1.Link{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "link1",
						Namespace: "test",
						UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
					},
					Spec: skupperv2alpha1.LinkSpec{
						Cost: 1,
						Endpoints: []skupperv2alpha1.Endpoint{
							{
								Name: string(qdr.RoleInterRouter),
								Host: "10.10.10.1",
								Port: "55671",
							},
						},
					},
				},
			},
			want:      "post-initialized",
			wantErr:   false,
			wantLinks: 1,
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.Link{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "link1",
						Namespace: "test",
					},
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := newSiteMocks("test", tt.k8sObjects, tt.skupperObjects, tt.skupperErrorMessage, false)
			assert.Assert(t, err)

			if tt.want == "initialized" {
				s.initialised = true
				err = createRouterConfigMock(s)
				assert.Assert(t, err)
			}

			if err := s.CheckLink(tt.args.name, tt.args.linkconfig); (err != nil) != tt.wantErr {
				t.Errorf("Site.CheckLink() error = %v, wantErr %v", err, tt.skupperErrorMessage)
			}

			if tt.want == "initialized" {
				linkConfigured := false
				if len(s.links) != tt.wantLinks {
					t.Errorf("Site.CheckLink() link not added")
				}
				link := s.links[tt.args.name].Definition()
				if link.Spec.Cost != tt.args.linkconfig.Spec.Cost {
					t.Errorf("Site.CheckLink() link not configured correctly")
				}
				for _, condition := range link.Status.Conditions {
					t.Log("In check link", condition.Type, condition.Status)
					if condition.Type == "Configured" && condition.Status == "True" {
						linkConfigured = true
					}
				}
				if linkConfigured == false {
					t.Errorf("Site.CheckLink() link not in configured state")
				}
				// test unlinking
				if err := s.unlink(tt.args.name); err != nil {
					t.Errorf("Site.unlink() link remove failure")
				}
				if len(s.links) != 0 {
					t.Errorf("Site.CheckLink() link not removed")
				}
			} else if tt.want == "post-initialized" {
				existing := s.links[tt.args.name]
				assert.Equal(t, false, existing.Definition().IsConfigured())
				s.initialised = true
				err = createRouterConfigMock(s)
				assert.Assert(t, err)
				if err := s.CheckLink(tt.args.name, tt.args.linkconfig); (err != nil) != tt.wantErr {
					t.Errorf("Site.CheckLink() error = %v, wantErr %v", err, tt.skupperErrorMessage)
				}
				existing = s.links[tt.args.name]
				assert.Equal(t, true, existing.Definition().IsConfigured())
			} else {
				// router not initialized
				numLinks := len(s.links)
				if numLinks != tt.wantLinks {
					t.Errorf("Site.CheckLink() incorrect links expected: want %d found %d", numLinks, tt.wantLinks)
				}
				// expect link status not configured
				if numLinks != 0 {
					link := s.links[tt.args.name].Definition()
					for _, condition := range link.Status.Conditions {
						if condition.Type == "Configured" && condition.Status == "True" {
							t.Errorf("Site.CheckLink() link in configured state but should not be")
						}
					}
				}
			}
		})
	}
}

func TestSite_verifySiteSpec(t *testing.T) {
	tests := []struct {
		name    string
		spec    skupperv2alpha1.SiteSpec
		wantErr string
	}{
		{
			name: "empty spec",
			spec: skupperv2alpha1.SiteSpec{},
		},
		{
			name: "edge without ha",
			spec: skupperv2alpha1.SiteSpec{Edge: true},
		},
		{
			name: "ha without edge",
			spec: skupperv2alpha1.SiteSpec{HA: true},
		},
		{
			name:    "edge with ha",
			spec:    skupperv2alpha1.SiteSpec{Edge: true, HA: true},
			wantErr: "Edge sites cannot have HA enabled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := newSiteMocks("test", nil, nil, "", false)
			assert.Assert(t, err)

			site := &skupperv2alpha1.Site{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "site1",
					Namespace: "test",
				},
				Spec: tt.spec,
			}
			err = s.verifySiteSpec(site)
			if tt.wantErr == "" {
				assert.Assert(t, err)
			} else {
				assert.Error(t, err, tt.wantErr)
			}
		})
	}
}

func TestSite_CheckRouterAccess(t *testing.T) {
	type args struct {
		name string
		la   *skupperv2alpha1.RouterAccess
	}
	tests := []struct {
		name                string
		args                args
		wantErr             bool
		wantLinkAccess      int
		want                string
		k8sObjects          []runtime.Object
		skupperObjects      []runtime.Object
		skupperErrorMessage string
	}{
		{
			name: "no router access config",
			args: args{
				name: "skupper-router",
			},
			// code silently ignores this failure
			wantErr:        false,
			wantLinkAccess: 0,
			want:           "initialized",
		},
		{
			name: "router access config",
			args: args{
				name: "skupper-router",
				la: &skupperv2alpha1.RouterAccess{
					TypeMeta: metav1.TypeMeta{
						APIVersion: "skupper.io/v2alpha1",
						Kind:       "RouterAccess",
					},
					ObjectMeta: metav1.ObjectMeta{
						Name:      "skupper-router",
						Namespace: "test",
					},
					Spec: skupperv2alpha1.RouterAccessSpec{
						AccessType: "nodeport",
					},
				},
			},
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.RouterAccess{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "skupper-router",
						Namespace: "test",
					},
				},
			},
			wantErr:        false,
			wantLinkAccess: 1,
			want:           "initialized",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := newSiteMocks("test", tt.k8sObjects, tt.skupperObjects, tt.skupperErrorMessage, true)
			assert.Assert(t, err)

			if tt.want == "initialized" {
				s.initialised = true
				err = createRouterConfigMock(s)
				assert.Assert(t, err)
			}

			if err = s.CheckRouterAccess(tt.args.name, tt.args.la); (err != nil) != tt.wantErr {
				t.Errorf("Site.CheckRouterAccess() error = %v, wantErr %v", err, tt.wantErr)
			}

			numLinkAccess := len(s.linkAccess)
			if tt.wantLinkAccess != numLinkAccess {
				t.Errorf("Site.CheckRouterAccess() expected link access not found expected %d, found %d", tt.wantLinkAccess, numLinkAccess)
			} else if tt.wantLinkAccess != 0 {
				if s.linkAccess["skupper-router"].Spec.AccessType != "nodeport" {
					t.Errorf("Site.CheckRouterAccess() incorrect values found")
				}
			}
		})
	}
}

func Test_NetworkStatusUpdate(t *testing.T) {
	type args struct {
		siteRecord []skupperv2alpha1.SiteRecord
	}
	tests := []struct {
		name                string
		args                args
		linkconfig          *skupperv2alpha1.Link
		wantErr             bool
		k8sObjects          []runtime.Object
		skupperObjects      []runtime.Object
		skupperErrorMessage string
	}{
		{
			name: "no site",
			args: args{
				siteRecord: []skupperv2alpha1.SiteRecord{
					{
						Id:        "",
						Name:      "site1",
						Namespace: "test",
						Platform:  "kubernetes",
						Version:   "1.8.0",
					},
				},
			},
			wantErr:             true,
			skupperErrorMessage: "NotFound",
		},
		{
			name: "site1",
			args: args{
				siteRecord: []skupperv2alpha1.SiteRecord{
					{
						Id:        "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
						Name:      "site1",
						Namespace: "test",
						Platform:  "podman",
						Version:   "1.8.0",
						Links: []skupperv2alpha1.LinkRecord{
							{
								Name:           "link1",
								RemoteSiteName: "east",
							},
						},
					},
				},
			},
			linkconfig: &skupperv2alpha1.Link{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "link1",
					Namespace: "test",
					UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
				},
				Spec: skupperv2alpha1.LinkSpec{
					Cost: 2,
					Endpoints: []skupperv2alpha1.Endpoint{
						{
							Name: string(qdr.RoleInterRouter),
							Host: "1.1.1.1",
							Port: "55671",
						},
					},
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := newSiteMocks("test", tt.k8sObjects, tt.skupperObjects, tt.skupperErrorMessage, false)
			assert.Assert(t, err)

			// add link
			if tt.linkconfig != nil {
				link, err := s.newLink(tt.linkconfig)
				assert.Assert(t, err)
				s.links[tt.linkconfig.ObjectMeta.Name] = link
			}

			if err := s.NetworkStatusUpdated(tt.args.siteRecord); (err != nil) != tt.wantErr {
				t.Errorf("Site.NetworkStatusUpdated() error = %v, wantErr %v", err, tt.wantErr)
			}

			if tt.wantErr == false {
				// verify network was updated
				foundConfig := false
				for _, network := range s.site.Status.Network {
					if network.Platform == "podman" && network.Version == "1.8.0" {
						foundConfig = true
					}
					if network.Platform == "kubernetes" && network.Version == "1.8.0" {
						foundConfig = true
					}
				}
				if foundConfig == false {
					t.Errorf("Site.NetworkStatusUpdated() network not updated")
				}
			}
		})
	}
}

func Test_CheckSecuredAccess(t *testing.T) {
	const namespace = "test"
	type args struct {
		name string
		sa   *skupperv2alpha1.SecuredAccess
	}
	tests := []struct {
		name               string
		haSite             bool
		skupperObjects     []runtime.Object
		args               args
		expectRotuerAccess func(t *testing.T, routeraccessList []skupperv2alpha1.RouterAccess)
	}{
		{
			name: "resolve RouterAccess endpoints",
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.RouterAccess{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "my-ra",
						Namespace: namespace,
					},
					Spec: skupperv2alpha1.RouterAccessSpec{
						AccessType: "local",
					},
				},
			},
			args: args{name: "my-ra", sa: &skupperv2alpha1.SecuredAccess{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-ra",
					Namespace: namespace,
				},
				Status: skupperv2alpha1.SecuredAccessStatus{Endpoints: []skupperv2alpha1.Endpoint{
					{
						Group: "skupper-router",
						Name:  "inter-router",
						Port:  "999",
						Host:  "my-ra.endpoints.testing",
					},
				}},
			}},
			expectRotuerAccess: func(t *testing.T, items []skupperv2alpha1.RouterAccess) {
				assert.Equal(t, 1, len(items), "expected exactly one RouterAccess resource")
				ra := items[0]
				resolved := func() metav1.Condition {
					for _, cond := range ra.Status.Conditions {
						if cond.Type == skupperv2alpha1.CONDITION_TYPE_RESOLVED {
							return cond
						}
					}
					t.Error("missing Resolved Condition")
					return metav1.Condition{}
				}()
				assert.Equal(t, resolved.Status, metav1.ConditionTrue)
				assert.DeepEqual(t, ra.Status.Endpoints, []skupperv2alpha1.Endpoint{
					{
						Group: "skupper-router",
						Name:  "inter-router",
						Port:  "999",
						Host:  "my-ra.endpoints.testing",
					},
				})
			},
		},
		{
			name:   "disable HA endpoints",
			haSite: true,
			skupperObjects: []runtime.Object{
				&skupperv2alpha1.RouterAccess{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "my-ra",
						Namespace: namespace,
					},
					Spec: skupperv2alpha1.RouterAccessSpec{
						AccessType: "local",
					},
					Status: skupperv2alpha1.RouterAccessStatus{
						Endpoints: []skupperv2alpha1.Endpoint{
							{
								Group: "skupper-router",
								Name:  "inter-router",
								Port:  "111",
								Host:  "my-ra.endpoints.testing",
							},
							{
								Group: "skupper-router-2",
								Name:  "inter-router",
								Port:  "999",
								Host:  "my-ra-2.endpoints.testing",
							},
						},
					},
				},
			},
			args: args{name: "my-ra-2", sa: nil},
			expectRotuerAccess: func(t *testing.T, items []skupperv2alpha1.RouterAccess) {
				assert.Equal(t, 1, len(items), "expected exactly one RouterAccess resource")
				ra := items[0]
				resolved := func() metav1.Condition {
					for _, cond := range ra.Status.Conditions {
						if cond.Type == skupperv2alpha1.CONDITION_TYPE_RESOLVED {
							return cond
						}
					}
					t.Error("missing Resolved Condition")
					return metav1.Condition{}
				}()
				assert.Equal(t, resolved.Status, metav1.ConditionTrue)
				assert.DeepEqual(t, ra.Status.Endpoints, []skupperv2alpha1.Endpoint{
					{
						Group: "skupper-router",
						Name:  "inter-router",
						Port:  "111",
						Host:  "my-ra.endpoints.testing",
					},
				})
			},
		},
		{
			name: "no matching router access",
			args: args{name: "my-ra", sa: &skupperv2alpha1.SecuredAccess{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "my-ra",
					Namespace: namespace,
				},
				Status: skupperv2alpha1.SecuredAccessStatus{Endpoints: []skupperv2alpha1.Endpoint{
					{
						Group: "skupper-router",
						Name:  "inter-router",
						Port:  "999",
						Host:  "my-ra.endpoints.testing",
					},
				}},
			}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := newSiteMocks(namespace, nil, tt.skupperObjects, "", false)
			if err != nil {
				t.Fatal(err)
			}

			{ // site state setup
				if tt.haSite {
					s.site.Spec.HA = true
				}
				s.StartRecovery(s.site)
				routerAccessList, err := s.clients.GetSkupperClient().SkupperV2alpha1().RouterAccesses(namespace).List(context.TODO(), metav1.ListOptions{})
				if err != nil {
					t.Fatal(err)
				}
				for _, ra := range routerAccessList.Items {
					if err := s.CheckRouterAccess(ra.Name, &ra); err != nil {
						t.Fatal(err)
					}
				}
				if err := s.Reconcile(s.site); err != nil {
					t.Fatal(err)
				}
			}

			if err := s.CheckSecuredAccess(tt.args.name, tt.args.sa); err != nil {
				t.Fatalf("unexpected CheckSecuredAccess error: %s", err)
			}

			{ // assertions
				if tt.expectRotuerAccess != nil {
					routerAccessList, err := s.clients.GetSkupperClient().SkupperV2alpha1().RouterAccesses(namespace).List(context.TODO(), metav1.ListOptions{})
					if err != nil {
						t.Fatal(err)
					}
					tt.expectRotuerAccess(t, routerAccessList.Items)
				}
			}
		})
	}
}

// --- helper

func newSiteMocks(namespace string, k8sObjects []runtime.Object, skupperObjects []runtime.Object, fakeSkupperError string, accessMgr bool) (*Site, error) {

	site := &skupperv2alpha1.Site{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "site1",
			Namespace: "test",
			UID:       "8a96ffdf-403b-4e4a-83a8-97d3d459adb6",
		},
		Spec: skupperv2alpha1.SiteSpec{
			DefaultIssuer: "skupper-spec-issuer-ca",
		},
		Status: skupperv2alpha1.SiteStatus{
			DefaultIssuer: "skupper-status-issuer-ca",
		},
	}
	skupperObjects = append(skupperObjects, site)
	client, err := fakeclient.NewFakeClient(namespace, k8sObjects, skupperObjects, fakeSkupperError)
	if err != nil {
		return nil, err
	}

	controller := watchers.NewEventProcessor("test", client)
	newSite := &Site{
		clients:       controller,
		bindings:      NewExtendedBindings(controller, ""),
		links:         make(map[string]*site1.Link),
		errors:        make(map[string]string),
		linkAccess:    make(map[string]*skupperv2alpha1.RouterAccess),
		certs:         certificates.NewCertificateManager(controller),
		access:        securedaccess.NewSecuredAccessManager(client, &securedaccess.Config{DefaultAccessType: "loadbalancer"}, nil),
		accessMapping: make(securedAccessMap),
		routerPods:    make(map[string]*corev1.Pod),
		sizes:         sizing.NewRegistry(),
		logger: slog.New(slog.Default().Handler()).With(
			slog.String("component", "kube.site.site"),
		),
		leadListeners: make(map[string]string),
	}
	newSite.bindings.init(NewMockBindingContext(map[string]TargetSelection{}), &qdr.RouterConfig{})

	newSite.site = site
	newSite.name = site.ObjectMeta.Name
	newSite.namespace = site.ObjectMeta.Namespace

	return newSite, nil
}

func createRouterConfigMock(s *Site) error {
	rc := qdr.InitialConfig(s.name+"-${HOSTNAME}", s.site.GetSiteId(), version.Version, s.isEdge(), 3)
	rc.AddAddress(qdr.Address{
		Prefix:       "mc",
		Distribution: "multicast",
	})

	err := s.createRouterConfig(&rc)
	if err != nil {
		return err
	}
	return nil
}

func Test_updateAccessTokensForDeletedSite(t *testing.T) {
	tests := []struct {
		name           string
		accessTokens   []*skupperv2alpha1.AccessToken
		wantUpdated    []string // names of tokens that should be updated
		wantNotUpdated []string // names of tokens that should NOT be updated
	}{
		{
			name: "update redeemed tokens",
			accessTokens: []*skupperv2alpha1.AccessToken{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "token-redeemed",
						Namespace:  "test",
						Generation: 1,
					},
					Spec: skupperv2alpha1.AccessTokenSpec{
						Url:  "https://example.com",
						Code: "test-code",
					},
					Status: skupperv2alpha1.AccessTokenStatus{
						Redeemed: true,
						Status: skupperv2alpha1.Status{
							StatusType: "Ready",
							Message:    "OK",
							Conditions: []metav1.Condition{
								{
									Type:               "Redeemed",
									Status:             metav1.ConditionTrue,
									Reason:             "Ready",
									Message:            "OK",
									LastTransitionTime: metav1.Now(),
									ObservedGeneration: 1,
								},
							},
						},
					},
				},
			},
			wantUpdated:    []string{"token-redeemed"},
			wantNotUpdated: []string{},
		},
		{
			name: "skip non-redeemed tokens",
			accessTokens: []*skupperv2alpha1.AccessToken{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "token-not-redeemed",
						Namespace:  "test",
						Generation: 1,
					},
					Spec: skupperv2alpha1.AccessTokenSpec{
						Url:  "https://example.com",
						Code: "test-code",
					},
					Status: skupperv2alpha1.AccessTokenStatus{
						Redeemed: false,
						Status: skupperv2alpha1.Status{
							StatusType: "Pending",
							Message:    "Not yet redeemed",
						},
					},
				},
			},
			wantUpdated:    []string{},
			wantNotUpdated: []string{"token-not-redeemed"},
		},
		{
			name: "mixed redeemed and non-redeemed tokens",
			accessTokens: []*skupperv2alpha1.AccessToken{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "token-redeemed-1",
						Namespace:  "test",
						Generation: 1,
					},
					Spec: skupperv2alpha1.AccessTokenSpec{
						Url:  "https://example.com",
						Code: "test-code-1",
					},
					Status: skupperv2alpha1.AccessTokenStatus{
						Redeemed: true,
						Status: skupperv2alpha1.Status{
							StatusType: "Ready",
							Message:    "OK",
							Conditions: []metav1.Condition{
								{
									Type:               "Redeemed",
									Status:             metav1.ConditionTrue,
									Reason:             "Ready",
									Message:            "OK",
									LastTransitionTime: metav1.Now(),
									ObservedGeneration: 1,
								},
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "token-not-redeemed",
						Namespace:  "test",
						Generation: 1,
					},
					Spec: skupperv2alpha1.AccessTokenSpec{
						Url:  "https://example.com",
						Code: "test-code-2",
					},
					Status: skupperv2alpha1.AccessTokenStatus{
						Redeemed: false,
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:       "token-redeemed-2",
						Namespace:  "test",
						Generation: 1,
					},
					Spec: skupperv2alpha1.AccessTokenSpec{
						Url:  "https://example.com",
						Code: "test-code-3",
					},
					Status: skupperv2alpha1.AccessTokenStatus{
						Redeemed: true,
						Status: skupperv2alpha1.Status{
							StatusType: "Ready",
							Message:    "OK",
							Conditions: []metav1.Condition{
								{
									Type:               "Redeemed",
									Status:             metav1.ConditionTrue,
									Reason:             "Ready",
									Message:            "OK",
									LastTransitionTime: metav1.Now(),
									ObservedGeneration: 1,
								},
							},
						},
					},
				},
			},
			wantUpdated:    []string{"token-redeemed-1", "token-redeemed-2"},
			wantNotUpdated: []string{"token-not-redeemed"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Convert tokens to runtime objects
			skupperObjects := []runtime.Object{}
			for _, token := range tt.accessTokens {
				skupperObjects = append(skupperObjects, token)
			}

			// Create site mock
			s, err := newSiteMocks("test", []runtime.Object{}, skupperObjects, "", false)
			assert.Assert(t, err)

			// Call the method
			s.updateAccessTokensForDeletedSite("test")

			// Verify updated tokens
			for _, tokenName := range tt.wantUpdated {
				token, err := s.clients.GetSkupperClient().SkupperV2alpha1().AccessTokens("test").Get(context.TODO(), tokenName, metav1.GetOptions{})
				if err != nil {
					t.Errorf("Failed to get token %s: %v", tokenName, err)
					continue
				}
				if token.Status.StatusType != "Error" {
					t.Errorf("Token %s: expected StatusType=Error, got %s", tokenName, token.Status.StatusType)
				}
				if token.Status.Message != "Already redeemed for a deleted site" {
					t.Errorf("Token %s: expected Message='Already redeemed for a deleted site', got %s", tokenName, token.Status.Message)
				}
				if !token.Status.Redeemed {
					t.Errorf("Token %s: expected Redeemed=true, got false", tokenName)
				}
			}

			// Verify non-updated tokens
			for _, tokenName := range tt.wantNotUpdated {
				token, err := s.clients.GetSkupperClient().SkupperV2alpha1().AccessTokens("test").Get(context.TODO(), tokenName, metav1.GetOptions{})
				if err != nil {
					t.Errorf("Failed to get token %s: %v", tokenName, err)
					continue
				}
				if token.Status.StatusType == "Error" && token.Status.Message == "Already redeemed for a deleted site" {
					t.Errorf("Token %s: should not have been updated but was", tokenName)
				}
			}
		})
	}
}
