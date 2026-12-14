package controller

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/skupperproject/skupper/internal/certs"
	internalclient "github.com/skupperproject/skupper/internal/kube/client"
	fakeclient "github.com/skupperproject/skupper/internal/kube/client/fake"
	"github.com/skupperproject/skupper/internal/kube/grants"
	kubeqdr "github.com/skupperproject/skupper/internal/kube/qdr"
	"github.com/skupperproject/skupper/internal/kube/resource"
	"github.com/skupperproject/skupper/internal/kube/securedaccess"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	skupperfake "github.com/skupperproject/skupper/pkg/generated/client/clientset/versioned/fake"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/wait"
	discoveryfake "k8s.io/client-go/discovery/fake"
	k8sfake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

type routingMetric struct{ count *atomic.Int64 }

func (m routingMetric) Inc() {
	if m.count != nil {
		m.count.Add(1)
	}
}
func (m routingMetric) Dec()            {}
func (m routingMetric) Observe(float64) { m.Inc() }

type routingMetrics struct{ site, access, gateway, certificate, accessRetries, siteRetries, accessNotifications atomic.Int64 }

func (*routingMetrics) NewAddedMetric(string) watchers.CounterMetric      { return routingMetric{} }
func (*routingMetrics) NewDepthMetric(string) watchers.GaugeMetric        { return routingMetric{} }
func (*routingMetrics) NewDelayedMetric(string) watchers.ObservableMetric { return routingMetric{} }
func (m *routingMetrics) NewRetriesMetric(kind string) watchers.CounterMetric {
	if kind == skupperv2alpha1.SchemeGroupVersion.String()+" SecuredAccess" {
		return routingMetric{&m.accessRetries}
	}
	if kind == "SiteScope" {
		return routingMetric{&m.siteRetries}
	}
	return routingMetric{}
}
func (m *routingMetrics) NewWorkDurationMetric(kind string) watchers.ObservableMetric {
	switch kind {
	case skupperv2alpha1.SchemeGroupVersion.String() + " SecuredAccess":
		return routingMetric{&m.accessNotifications}
	case "SiteScope":
		return routingMetric{&m.site}
	case "AccessScope":
		return routingMetric{&m.access}
	case "CertificateScope":
		return routingMetric{&m.certificate}
	default:
		return routingMetric{}
	}
}

func routingConfig(access *securedaccess.Config) *Config {
	return &Config{Namespace: "controller", Name: "routing-test", GrantConfig: &grants.GrantConfig{}, SecuredAccessConfig: access}
}

var routingRevision atomic.Uint64

func advanceRoutingVersions(clients internalclient.Clients) {
	for _, fake := range []*k8stesting.Fake{&clients.GetSkupperClient().(*skupperfake.Clientset).Fake, &clients.GetKubeClient().(*k8sfake.Clientset).Fake} {
		fake.PrependReactor("update", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
			obj, err := meta.Accessor(action.(k8stesting.UpdateAction).GetObject())
			if err != nil {
				return true, nil, err
			}
			obj.SetResourceVersion(strconv.FormatUint(routingRevision.Add(1), 10))
			return false, nil, nil
		})
	}
}

// Use production registration and real informers, with serial queue processing
// on the test goroutine so assertions never race domain state. No manual cache
// population, domain Handle calls or resource callback invocation.
func routingController(t *testing.T, clients internalclient.Clients, access *securedaccess.Config, options ...watchers.EventProcessorCustomizer) (*Controller, func()) {
	t.Helper()
	enableSSA(clients)
	// Preserve the current spec when the fake client updates status.
	if skupper, ok := clients.GetSkupperClient().(*skupperfake.Clientset); ok {
		skupper.PrependReactor("update", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
			if action.GetSubresource() != "status" {
				return false, nil, nil
			}
			update := action.(k8stesting.UpdateAction).GetObject()
			metadata, err := meta.Accessor(update)
			if err != nil {
				return true, nil, err
			}
			stored, err := skupper.Tracker().Get(action.GetResource(), action.GetNamespace(), metadata.GetName())
			if err != nil {
				return true, nil, err
			}
			var merged runtime.Object
			switch update := update.(type) {
			case *skupperv2alpha1.Certificate:
				copy := stored.(*skupperv2alpha1.Certificate).DeepCopy()
				copy.Status = update.DeepCopy().Status
				copy.ResourceVersion = update.ResourceVersion
				merged = copy
			case *skupperv2alpha1.SecuredAccess:
				copy := stored.(*skupperv2alpha1.SecuredAccess).DeepCopy()
				copy.Status = update.DeepCopy().Status
				copy.ResourceVersion = update.ResourceVersion
				merged = copy
			default:
				return false, nil, nil
			}
			err = skupper.Tracker().Update(action.GetResource(), merged, action.GetNamespace())
			return true, merged, err
		})
		advanceRoutingVersions(clients)
	}
	c, err := NewController(clients, routingConfig(access), options...)
	assert.NilError(t, err)
	stop := make(chan struct{})
	c.stopCh, c.siteScope.Stop = stop, stop
	c.eventProcessor.StartWatchers(stop)
	syncContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	assert.Assert(t, c.eventProcessor.WaitForCacheSync(syncContext.Done()), "all registered inventories must sync before scope processing")
	c.namespaces.recover()
	var stopped atomic.Bool
	shutdown := func() {
		if stopped.CompareAndSwap(false, true) {
			close(stop)
			c.eventProcessor.Stop()
			c.stopPodWatches()
		}
	}
	t.Cleanup(shutdown)
	return c, shutdown
}

func routingUntil(t *testing.T, c *Controller, description string, check func() bool) {
	t.Helper()
	err := wait.PollUntilContextTimeout(context.Background(), 10*time.Millisecond, 10*time.Second, true, func(context.Context) (bool, error) {
		c.eventProcessor.TestProcessAll()
		return check(), nil
	})
	assert.NilError(t, err, description)
}

func TestRoutingCertificateWatchDelivery(t *testing.T) {
	ctx := context.Background()
	leaf := &skupperv2alpha1.Certificate{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "leaf", UID: "leaf"},
		Spec:       skupperv2alpha1.CertificateSpec{Ca: "ca", Subject: "server", Hosts: []string{"example.test", "10.1.2.3"}, Server: true},
	}
	second := leaf.DeepCopy()
	second.Name, second.UID = "second", "second"
	clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{leaf, second}, "")
	assert.NilError(t, err)
	c, _ := routingController(t, clients, &securedaccess.Config{})
	definitions := clients.Skupper.SkupperV2alpha1().Certificates("test")
	secrets := clients.Kube.CoreV1().Secrets("test")
	routingUntil(t, c, "initial Certificate list reports missing CA", func() bool {
		current, _ := definitions.Get(ctx, "leaf", metav1.GetOptions{})
		return current != nil && meta.IsStatusConditionFalse(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_READY)
	})
	ca, err := certs.GenerateSecret("ca", "test CA", nil, 8*time.Hour, nil)
	assert.NilError(t, err)
	ca.Namespace = "test"
	_, err = secrets.Create(ctx, ca, metav1.CreateOptions{})
	assert.NilError(t, err)
	// Only the Secret arrives now: both differently named CA dependents wake.
	routingUntil(t, c, "CA arrival wakes both consumers", func() bool {
		for _, name := range []string{"leaf", "second"} {
			current, _ := definitions.Get(ctx, name, metav1.GetOptions{})
			if current == nil || !meta.IsStatusConditionTrue(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_READY) {
				return false
			}
		}
		return true
	})
	before, err := secrets.Get(ctx, "leaf", metav1.GetOptions{})
	assert.NilError(t, err)
	decoded, err := certs.DecodeCertificate(before.Data["tls.crt"])
	assert.NilError(t, err)
	assert.Equal(t, decoded.Subject.CommonName, "server")
	assert.NilError(t, decoded.VerifyHostname("example.test"))
	assert.NilError(t, decoded.VerifyHostname("10.1.2.3"))
	assert.NilError(t, secrets.Delete(ctx, "leaf", metav1.DeleteOptions{}))
	routingUntil(t, c, "same-name Secret deletion recreates output", func() bool {
		current, err := secrets.Get(ctx, "leaf", metav1.GetOptions{})
		return err == nil && string(current.Data["tls.crt"]) != string(before.Data["tls.crt"])
	})
	current, err := definitions.Get(ctx, "leaf", metav1.GetOptions{})
	assert.NilError(t, err)
	current.Spec.Subject, current.Spec.Hosts = "external", []string{"new.example"}
	_, err = definitions.Update(ctx, current, metav1.UpdateOptions{})
	assert.NilError(t, err)
	routingUntil(t, c, "external Certificate spec reaches Secret", func() bool {
		secret, err := secrets.Get(ctx, "leaf", metav1.GetOptions{})
		if err != nil {
			return false
		}
		certificate, err := certs.DecodeCertificate(secret.Data["tls.crt"])
		return err == nil && certificate.Subject.CommonName == "external" && certificate.VerifyHostname("new.example") == nil
	})
}

func TestRoutingStaleListenerServiceDeleteRetries(t *testing.T) {
	ctx := context.Background()
	definition := f.site("site", "test", "none", false, false)
	listener := f.listener("listener", "test", "stale", 8080)
	clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{definition, listener}, "")
	assert.NilError(t, err)
	metrics := &routingMetrics{}
	noResync := func(p *watchers.EventProcessor) { p.SetResync(0); p.SetResyncShort(0) }
	c, _ := routingController(t, clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}}, watchers.WithMetricsProvider(metrics), noResync)
	services := clients.Kube.CoreV1().Services("test")
	routingUntil(t, c, "Listener Service created", func() bool {
		_, err := services.Get(ctx, "stale", metav1.GetOptions{})
		return err == nil
	})
	before, err := services.Get(ctx, "stale", metav1.GetOptions{})
	assert.NilError(t, err)
	var deny atomic.Bool
	deny.Store(true)
	var failures atomic.Int64
	clients.Kube.(*k8sfake.Clientset).PrependReactor("delete", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		if deny.Load() {
			failures.Add(1)
			return true, nil, apierrors.NewConflict(corev1.Resource("services"), "stale", errors.New("injected delete conflict"))
		}
		return false, nil, nil
	})
	assert.NilError(t, clients.Skupper.SkupperV2alpha1().Listeners("test").Delete(ctx, listener.Name, metav1.DeleteOptions{}))
	routingUntil(t, c, "failed stale Service deletion reaches Site retries", func() bool {
		return failures.Load() >= 2 && metrics.siteRetries.Load() > 0
	})
	after, err := services.Get(ctx, "stale", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.DeepEqual(t, after, before)
	deny.Store(false)
	routingUntil(t, c, "Site retry deletes stale Service", func() bool {
		_, err := services.Get(ctx, "stale", metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	})
}

func TestRoutingSiteCertificateCreateFailureRetries(t *testing.T) {
	ctx := context.Background()
	definition := f.site("site", "test", "none", false, false)
	clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{definition}, "")
	assert.NilError(t, err)
	var deny atomic.Bool
	deny.Store(true)
	var failures atomic.Int64
	clients.Skupper.(*skupperfake.Clientset).PrependReactor("create", "certificates", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.(k8stesting.CreateAction).GetObject().(*skupperv2alpha1.Certificate).Name == "skupper-site-ca" && deny.Load() {
			failures.Add(1)
			return true, nil, errors.New("site CA creation denied")
		}
		return false, nil, nil
	})
	metrics := &routingMetrics{}
	noResync := func(p *watchers.EventProcessor) { p.SetResync(0); p.SetResyncShort(0) }
	c, _ := routingController(t, clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}}, watchers.WithMetricsProvider(metrics), noResync)
	sites := clients.Skupper.SkupperV2alpha1().Sites("test")
	routingUntil(t, c, "CA authoring failure survives successful failure status", func() bool {
		current, err := sites.Get(ctx, definition.Name, metav1.GetOptions{})
		if err != nil {
			return false
		}
		condition := meta.FindStatusCondition(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
		return failures.Load() >= 2 && metrics.siteRetries.Load() > 0 && condition != nil && condition.Status == metav1.ConditionFalse && strings.Contains(condition.Message, "site CA creation denied")
	})
	deny.Store(false)
	routingUntil(t, c, "Site retry recovers CA authoring", func() bool {
		current, err := sites.Get(ctx, definition.Name, metav1.GetOptions{})
		_, secretErr := clients.Kube.CoreV1().Secrets("test").Get(ctx, "skupper-site-ca", metav1.GetOptions{})
		return err == nil && secretErr == nil && meta.IsStatusConditionTrue(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
	})
}

func TestRoutingAccessDependenciesAndRestart(t *testing.T) {
	ctx := context.Background()
	sa := &skupperv2alpha1.SecuredAccess{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "edge", UID: "access"},
		Spec: skupperv2alpha1.SecuredAccessSpec{AccessType: "local", Issuer: "issuer", Certificate: "shared",
			Ports: []skupperv2alpha1.SecuredAccessPort{{Name: "alpha", Port: 8080, TargetPort: 8181}}},
	}
	blocker := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "edge", UID: "foreign"}}
	clients, err := fakeclient.NewFakeClient("test", []runtime.Object{blocker}, []runtime.Object{sa}, "")
	assert.NilError(t, err)
	clients.Discovery.(*discoveryfake.FakeDiscovery).Resources = nil
	var deny atomic.Bool
	var failed atomic.Int64
	clients.Kube.(*k8sfake.Clientset).PrependReactor("delete", "services", func(k8stesting.Action) (bool, runtime.Object, error) {
		if deny.Load() {
			failed.Add(1)
			return true, nil, errors.New("injected cleanup failure")
		}
		return false, nil, nil
	})
	config := &securedaccess.Config{EnabledAccessTypes: []string{"local"}}
	noResync := func(p *watchers.EventProcessor) { p.SetResync(0); p.SetResyncShort(0) }
	c, stop := routingController(t, clients, config, noResync)
	assert.Assert(t, c.accessCaches.Gateways == nil && c.accessCaches.TLSRoutes == nil && c.accessCaches.HTTPProxies == nil, "absent providers must stay unavailable, not synced-empty")
	accesses := clients.Skupper.SkupperV2alpha1().SecuredAccesses("test")
	certificates := clients.Skupper.SkupperV2alpha1().Certificates("test")
	services := clients.Kube.CoreV1().Services("test")
	routingUntil(t, c, "foreign same-name blocker is refused", func() bool {
		current, _ := accesses.Get(ctx, "edge", metav1.GetOptions{})
		return current != nil && len(current.Status.Conditions) > 0 && !current.IsReady()
	})
	foreign, err := services.Get(ctx, "edge", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, foreign.UID, blocker.UID)
	assert.NilError(t, services.Delete(ctx, "edge", metav1.DeleteOptions{}))
	routingUntil(t, c, "unfiltered blocker deletion wakes Access", func() bool {
		current, _ := accesses.Get(ctx, "edge", metav1.GetOptions{})
		return current != nil && current.IsReady()
	})
	current, err := accesses.Get(ctx, "edge", metav1.GetOptions{})
	assert.NilError(t, err)
	current.Spec.Certificate = "replacement"
	_, err = accesses.Update(ctx, current, metav1.UpdateOptions{})
	assert.NilError(t, err)
	routingUntil(t, c, "retarget discovers old aggregate from surviving owners", func() bool {
		_, oldErr := certificates.Get(ctx, "shared", metav1.GetOptions{})
		next, newErr := certificates.Get(ctx, "replacement", metav1.GetOptions{})
		return apierrors.IsNotFound(oldErr) && newErr == nil && next.Spec.Ca == "issuer"
	})
	current, err = accesses.Get(ctx, "edge", metav1.GetOptions{})
	assert.NilError(t, err)
	current.Spec.Issuer = ""
	_, err = accesses.Update(ctx, current, metav1.UpdateOptions{})
	assert.NilError(t, err)
	routingUntil(t, c, "issuer removal cleans last aggregate", func() bool {
		_, err := certificates.Get(ctx, "replacement", metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	})
	deny.Store(true)
	assert.NilError(t, accesses.Delete(ctx, "edge", metav1.DeleteOptions{}))
	routingUntil(t, c, "deleted own key retries failed cleanup", func() bool { return failed.Load() >= 2 })
	_, err = services.Get(ctx, "edge", metav1.GetOptions{})
	assert.NilError(t, err, "failed cleanup must leave a durable reconstruction source")
	stop()
	deny.Store(false)
	c, _ = routingController(t, clients, config, noResync)
	routingUntil(t, c, "restart inventory reconstructs cleanup with definition absent", func() bool {
		_, err := services.Get(ctx, "edge", metav1.GetOptions{})
		return apierrors.IsNotFound(err)
	})
}

func TestRoutingDeletedAccessWithoutOwnedOutputs(t *testing.T) {
	ctx := context.Background()
	sa := &skupperv2alpha1.SecuredAccess{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "empty", UID: "empty"}, Spec: skupperv2alpha1.SecuredAccessSpec{AccessType: "disabled"}}
	foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "empty", UID: "foreign"}}
	clients, err := fakeclient.NewFakeClient("test", []runtime.Object{foreign}, []runtime.Object{sa}, "")
	assert.NilError(t, err)
	metrics := &routingMetrics{}
	c, _ := routingController(t, clients, &securedaccess.Config{}, watchers.WithMetricsProvider(metrics), func(p *watchers.EventProcessor) { p.SetResync(0); p.SetResyncShort(0) })
	api := clients.Skupper.SkupperV2alpha1().SecuredAccesses("test")
	routingUntil(t, c, "initial invalid Access is observed", func() bool {
		current, _ := api.Get(ctx, sa.Name, metav1.GetOptions{})
		return current != nil && len(current.Status.Conditions) != 0
	})
	// Drain its final status observation before measuring the absent own key.
	routingUntil(t, c, "status reached cache", func() bool {
		current, _ := c.accessCaches.Accesses.Get(sa.Key())
		return current != nil && len(current.Status.Conditions) != 0
	})
	c.eventProcessor.TestProcessAll()
	before := metrics.access.Load()
	assert.NilError(t, api.Delete(ctx, sa.Name, metav1.DeleteOptions{}))
	routingUntil(t, c, "deleted definition still enqueues own scope without inventory", func() bool {
		current, _ := c.accessCaches.Accesses.Get(sa.Key())
		return current == nil && metrics.access.Load() > before
	})
	services, err := clients.Kube.CoreV1().Services("test").List(ctx, metav1.ListOptions{})
	assert.NilError(t, err)
	assert.Equal(t, len(services.Items), 1)
	assert.Equal(t, services.Items[0].UID, foreign.UID)
	assert.Equal(t, len(services.Items[0].OwnerReferences), 0)
}

func TestRoutingLegacyRouterAccess(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failStatus bool
	}{
		{name: "deletion"},
		{name: "callback error", failStatus: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			site := f.site("mysite", "test", "none", false, false)
			ra := f.routerAccess("edge", "test", "local", "", false, "", f.role("inter-router", 55671))
			ra.UID = "router-access"
			clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{site, ra}, "")
			assert.NilError(t, err)
			// Fake clients lack API-server UID allocation. Provider write authorization
			// requires real Access identity even for resources authored during recovery.
			clients.Skupper.(*skupperfake.Clientset).PrependReactor("create", "securedaccesses", func(action k8stesting.Action) (bool, runtime.Object, error) {
				object := action.(k8stesting.CreateAction).GetObject().(*skupperv2alpha1.SecuredAccess)
				object.UID = types.UID(object.Name)
				return false, nil, nil
			})
			var failNext atomic.Bool
			clients.Skupper.(*skupperfake.Clientset).PrependReactor("update", "routeraccesses", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if action.GetSubresource() == "status" && failNext.Swap(false) {
					return true, nil, errors.New("injected RouterAccess status failure")
				}
				return false, nil, nil
			})
			metrics := &routingMetrics{}
			enableSSA(clients)
			advanceRoutingVersions(clients)
			c, err := NewController(clients, routingConfig(&securedaccess.Config{EnabledAccessTypes: []string{"local"}}), watchers.WithMetricsProvider(metrics))
			assert.NilError(t, err)
			stop := make(chan struct{})
			t.Cleanup(func() {
				close(stop)
				c.eventProcessor.Stop()
			})
			assert.NilError(t, c.init(stop)) // One complete initial inventory barrier.
			api := clients.Skupper.SkupperV2alpha1().RouterAccesses("test")
			routingUntil(t, c, "Access endpoints propagate through legacy Site callback", func() bool {
				current, _ := api.Get(ctx, ra.Name, metav1.GetOptions{})
				return current != nil && len(current.Status.Endpoints) > 0
			})
			accesses := clients.Skupper.SkupperV2alpha1().SecuredAccesses("test")
			_, err = accesses.Get(ctx, "edge", metav1.GetOptions{})
			assert.NilError(t, err)
			if tc.failStatus {
				// Clear endpoints to trigger a RouterAccess status repair.
				observed, err := api.Get(ctx, ra.Name, metav1.GetOptions{})
				assert.NilError(t, err)
				observed.Status.Endpoints = nil
				_, err = api.UpdateStatus(ctx, observed, metav1.UpdateOptions{})
				assert.NilError(t, err)
				failNext.Store(true)
				routingUntil(t, c, "RouterAccess status errors reach Site scope retry", func() bool { return metrics.siteRetries.Load() > 0 })
				return
			}
			// Watch endpoint withdrawal before reconciliation recreates the Access.
			changes, err := api.Watch(ctx, metav1.ListOptions{})
			assert.NilError(t, err)
			defer changes.Stop()
			assert.NilError(t, accesses.Delete(ctx, "edge", metav1.DeleteOptions{}))
			routingUntil(t, c, "nil Access observation withdraws legacy RouterAccess endpoints", func() bool {
				for {
					select {
					case event := <-changes.ResultChan():
						current := event.Object.(*skupperv2alpha1.RouterAccess)
						if current.Name == ra.Name && len(current.Status.Endpoints) == 0 {
							return true
						}
					default:
						return false
					}
				}
			})
		})
	}
}

func TestRoutingOptionalProviderRegistration(t *testing.T) {
	clients, err := fakeclient.NewFakeClient("test", nil, nil, "")
	assert.NilError(t, err)
	discovery := clients.Discovery.(*discoveryfake.FakeDiscovery)
	installed := discovery.Resources
	discovery.Resources = nil
	config := routingConfig(&securedaccess.Config{})
	old, err := NewController(clients, config)
	assert.NilError(t, err)
	defer old.eventProcessor.Stop()
	assert.Assert(t, old.accessCaches.Gateways == nil && old.accessCaches.TLSRoutes == nil && old.accessCaches.HTTPProxies == nil)
	// CRD appearance alone cannot create a subscription in the old controller.
	discovery.Resources = installed
	assert.Assert(t, old.accessCaches.Gateways == nil)
	fresh, err := NewController(clients, config)
	assert.NilError(t, err)
	defer fresh.eventProcessor.Stop()
	assert.Assert(t, fresh.accessCaches.Gateways != nil && fresh.accessCaches.TLSRoutes != nil && fresh.accessCaches.HTTPProxies != nil)
	assert.Assert(t, !fresh.accessCaches.Gateways.HasSynced()(), "registered does not mean synced-empty")
	stop := make(chan struct{})
	defer close(stop)
	fresh.eventProcessor.StartWatchers(stop)
	syncContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	assert.Assert(t, fresh.eventProcessor.WaitForCacheSync(syncContext.Done()))
	assert.Equal(t, len(fresh.accessCaches.Gateways.List()), 0)
	assert.Assert(t, fresh.accessCaches.Gateways.HasSynced()(), "only a completed list is authoritative empty inventory")
}

func TestSiteScopeInputIsolation(t *testing.T) {
	for _, occupied := range []bool{false, true} {
		name := "malformed network status"
		if occupied {
			name = "occupied default access"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			definition := f.site("site", "test", "none", false, false)
			objects := []runtime.Object{definition, f.listener("listener", "test", "frontend", 8080), f.connectorWithSelector("unmatched", "test", "app=absent", 8080)}
			var native []runtime.Object
			var access *skupperv2alpha1.RouterAccess
			if occupied {
				definition.Spec.LinkAccess = "default"
				access = f.routerAccess("skupper-router", "test", "local", "", false, "", f.role("edge", 45672))
				access.UID = "user-access"
				objects = append(objects, access)
			} else {
				native = append(native, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "skupper-network-status"}, Data: map[string]string{"NetworkStatus": "{bad"}})
			}
			clients, err := fakeclient.NewFakeClient("test", native, objects, "")
			assert.NilError(t, err)
			h := newSiteScopeTest(t, clients)
			if occupied {
				assert.ErrorContains(t, h.run(), "name is occupied")
			} else {
				assert.NilError(t, h.run())
			}
			api := clients.Skupper.SkupperV2alpha1()
			listener, err := api.Listeners("test").Get(ctx, "listener", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Assert(t, listener.IsConfigured())
			_, err = clients.Kube.CoreV1().Services("test").Get(ctx, "frontend", metav1.GetOptions{})
			assert.NilError(t, err)
			current, err := api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
			assert.NilError(t, err)
			condition := meta.FindStatusCondition(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
			assert.Assert(t, condition != nil)
			if occupied {
				assert.Equal(t, condition.Status, metav1.ConditionFalse)
				assert.Assert(t, strings.Contains(condition.Message, "name is occupied"))
				observed, err := api.RouterAccesses("test").Get(ctx, access.Name, metav1.GetOptions{})
				assert.NilError(t, err)
				assert.DeepEqual(t, observed.Spec, access.Spec)
				assert.Equal(t, observed.UID, access.UID)
				assert.Equal(t, len(observed.OwnerReferences), 0)
			} else {
				assert.Equal(t, condition.Status, metav1.ConditionTrue)
				assert.NilError(t, api.Listeners("test").Delete(ctx, "listener", metav1.DeleteOptions{}))
				assert.NilError(t, h.run())
				_, err := clients.Kube.CoreV1().Services("test").Get(ctx, "frontend", metav1.GetOptions{})
				assert.Assert(t, apierrors.IsNotFound(err))
				current, err = api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
				assert.NilError(t, err)
				assert.Assert(t, meta.IsStatusConditionTrue(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED))
			}
		})
	}
}

func TestRoutingMatchingRequiresReadyRouter(t *testing.T) {
	ctx := context.Background()
	listener := f.listener("listener", "test", "frontend", 8080)
	connector := f.connector("connector", "test", "backend.example", 8080)
	listener.Spec.RoutingKey, connector.Spec.RoutingKey = "route", "route"
	multi := f.multiKeyListener("multi", "test", "multi", 8081)
	multi.Spec.Strategy.Priority.RoutingKeys = []string{"route", "missing"}
	attached := f.attachedConnector("attached", "test", "test", "app=backend", 8080)
	binding := f.attachedConnectorBinding("attached", "test", "test")
	binding.Spec.RoutingKey = "route"
	backend := f.pod("backend", "test", map[string]string{"app": "backend"}, nil, f.podStatus("10.2.0.4", corev1.PodRunning, f.podCondition(corev1.PodReady, corev1.ConditionTrue)))
	network := f.skupperNetworkStatus("test", f.networkStatusInfo("site", "test", map[string]string{"route": "listener"}, map[string]string{"route": "backend"}).info())
	clients, err := fakeclient.NewFakeClient("test", []runtime.Object{network, backend}, []runtime.Object{f.site("site", "test", "none", false, false), listener, connector, multi, attached, binding}, "")
	assert.NilError(t, err)
	c, _ := routingController(t, clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}})
	api := clients.Skupper.SkupperV2alpha1()
	check := func(matched bool, message string) {
		t.Helper()
		routingUntil(t, c, "matching follows running router and current network observations", func() bool {
			l, _ := api.Listeners("test").Get(ctx, listener.Name, metav1.GetOptions{})
			v, _ := api.Connectors("test").Get(ctx, connector.Name, metav1.GetOptions{})
			m, _ := api.MultiKeyListeners("test").Get(ctx, multi.Name, metav1.GetOptions{})
			b, _ := api.AttachedConnectorBindings("test").Get(ctx, binding.Name, metav1.GetOptions{})
			if l == nil || v == nil || m == nil || b == nil {
				return false
			}
			for _, status := range []struct {
				conditions []metav1.Condition
				condition  string
			}{
				{l.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_MATCHED},
				{v.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_MATCHED},
				{m.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_OPERATIONAL},
				{b.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_MATCHED},
			} {
				condition := meta.FindStatusCondition(status.conditions, status.condition)
				if condition == nil || meta.IsStatusConditionTrue(status.conditions, status.condition) != matched || !meta.IsStatusConditionTrue(status.conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED) || (message != "" && condition.Message != message) {
					return false
				}
				ready := meta.FindStatusCondition(status.conditions, skupperv2alpha1.CONDITION_TYPE_READY)
				if ready == nil || (ready.Status == metav1.ConditionTrue) != matched || ready.Reason != condition.Reason || ready.Message != condition.Message {
					return false
				}
			}
			if m.Status.HasDestination != matched || m.Status.Strategy == nil || m.Status.Strategy.Priority == nil {
				return false
			}
			if (m.Status.StatusType == skupperv2alpha1.StatusReady) != matched {
				return false
			}
			wantKeys := []string{}
			if matched {
				wantKeys = []string{"route"}
			}
			if !slices.Equal(m.Status.Strategy.Priority.RoutingKeysReachable, wantKeys) {
				return false
			}
			return true
		})
	}
	check(false, "Router is not running")
	_, err = clients.Kube.CoreV1().Pods("test").Create(ctx, f.pod("router", "test", map[string]string{"skupper.io/component": "router", "skupper.io/type": "site"}, nil, f.podStatus("10.2.0.3", corev1.PodRunning, f.podCondition(corev1.PodReady, corev1.ConditionTrue))), metav1.CreateOptions{})
	assert.NilError(t, err)
	check(true, "")
	cms := clients.Kube.CoreV1().ConfigMaps("test")
	broken, err := cms.Get(ctx, network.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	broken.Data = map[string]string{"NetworkStatus": "{bad"}
	_, err = cms.Update(ctx, broken, metav1.UpdateOptions{})
	assert.NilError(t, err)
	check(false, "Network status unavailable")
	broken, err = cms.Get(ctx, network.Name, metav1.GetOptions{})
	assert.NilError(t, err)
	broken.Data = network.Data
	_, err = cms.Update(ctx, broken, metav1.UpdateOptions{})
	assert.NilError(t, err)
	check(true, "")
	router, err := cms.Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.NilError(t, err)
	data := router.DeepCopy().Data
	router.Data = map[string]string{"skrouterd.json": "{bad"}
	_, err = cms.Update(ctx, router, metav1.UpdateOptions{})
	assert.NilError(t, err)
	routingUntil(t, c, "incomplete derivation reports configuration failure without inventing router readiness", func() bool {
		l, _ := api.Listeners("test").Get(ctx, listener.Name, metav1.GetOptions{})
		v, _ := api.Connectors("test").Get(ctx, connector.Name, metav1.GetOptions{})
		if l == nil || v == nil {
			return false
		}
		for _, conditions := range [][]metav1.Condition{l.Status.Conditions, v.Status.Conditions} {
			if !meta.IsStatusConditionFalse(conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED) || !meta.IsStatusConditionTrue(conditions, skupperv2alpha1.CONDITION_TYPE_MATCHED) {
				return false
			}
		}
		return true
	})
	router, err = cms.Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.NilError(t, err)
	router.Data = data
	_, err = cms.Update(ctx, router, metav1.UpdateOptions{})
	assert.NilError(t, err)
	check(true, "")
	assert.NilError(t, clients.Kube.CoreV1().Pods("test").Delete(ctx, "router", metav1.DeleteOptions{}))
	check(false, "Router is not running")
}

func TestRoutingEdgeRouterAccess(t *testing.T) {
	ctx := context.Background()
	definition := f.site("site", "test", "local", false, false)
	cases := []struct {
		name  string
		roles []skupperv2alpha1.RouterAccessRole
	}{
		{"mixed", []skupperv2alpha1.RouterAccessRole{f.role("edge", 45673), f.role("inter-router", 55673)}},
		{"interior", []skupperv2alpha1.RouterAccessRole{f.role("inter-router", 55674)}},
		{"edge", []skupperv2alpha1.RouterAccessRole{f.role("edge", 45675)}},
	}
	link := &skupperv2alpha1.Link{ObjectMeta: metav1.ObjectMeta{Name: "upstream", Namespace: "test"}, Spec: skupperv2alpha1.LinkSpec{
		TlsCredentials: "upstream-tls", Endpoints: []skupperv2alpha1.Endpoint{{Name: "inter-router", Host: "interior.example", Port: "55671"}, {Name: "edge", Host: "edge.example", Port: "45671"}},
	}}
	objects := []runtime.Object{definition, f.listener("listener", "test", "frontend", 8080), link}
	for _, tc := range cases {
		access := f.routerAccess(tc.name, "test", "local", "", false, "", tc.roles...)
		access.UID = types.UID(tc.name)
		objects = append(objects, access)
	}
	credential := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "upstream-tls", Namespace: "test"}, Type: corev1.SecretTypeOpaque, Data: map[string][]byte{"ca.crt": []byte("public-ca")}}
	clients, err := fakeclient.NewFakeClient("test", []runtime.Object{credential}, objects, "")
	assert.NilError(t, err)
	clients.Skupper.(*skupperfake.Clientset).PrependReactor("create", "securedaccesses", func(action k8stesting.Action) (bool, runtime.Object, error) {
		object := action.(k8stesting.CreateAction).GetObject().(*skupperv2alpha1.SecuredAccess)
		object.UID = types.UID(object.Name)
		return false, nil, nil
	})
	c, _ := routingController(t, clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}})
	api := clients.Skupper.SkupperV2alpha1()
	check := func(edge bool) {
		t.Helper()
		routingUntil(t, c, "RouterAccess roles, exposure and status follow Site mode", func() bool {
			current, _ := api.Sites("test").Get(ctx, definition.Name, metav1.GetOptions{})
			listener, _ := api.Listeners("test").Get(ctx, "listener", metav1.GetOptions{})
			cm, _ := clients.Kube.CoreV1().ConfigMaps("test").Get(ctx, "skupper-router", metav1.GetOptions{})
			if current == nil || listener == nil || cm == nil || meta.IsStatusConditionTrue(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED) == edge || !listener.IsConfigured() {
				return false
			}
			if edge && !strings.Contains(current.Status.Message, "spec.linkAccess") {
				return false
			}
			outbound, _ := api.Links("test").Get(ctx, "upstream", metav1.GetOptions{})
			if outbound == nil || !meta.IsStatusConditionTrue(outbound.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED) {
				return false
			}
			config, err := kubeqdr.GetRouterConfigFromConfigMap(cm)
			if err != nil || config == nil || (config.Metadata.Mode == "edge") != edge {
				return false
			}
			for _, tc := range cases {
				access, _ := api.RouterAccesses("test").Get(ctx, tc.name, metav1.GetOptions{})
				if access == nil {
					return false
				}
				invalid := edge
				condition := meta.FindStatusCondition(access.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
				if condition == nil || (condition.Status == metav1.ConditionTrue) == invalid {
					return false
				}
				if invalid && (condition.Reason != "Error" || !strings.Contains(condition.Message, "edge Site") || len(access.Status.Endpoints) != 0 || meta.IsStatusConditionTrue(access.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_READY) || meta.IsStatusConditionTrue(access.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_RESOLVED)) {
					return false
				}
				if !invalid && len(access.Status.Endpoints) == 0 {
					return false
				}
				_, err = api.SecuredAccesses("test").Get(ctx, tc.name, metav1.GetOptions{})
				if (invalid && !apierrors.IsNotFound(err)) || (!invalid && err != nil) {
					return false
				}
				for _, role := range tc.roles {
					_, exists := config.Listeners[tc.name+"-"+role.Name]
					if exists == invalid {
						return false
					}
				}
			}
			defaultAccess, _ := api.RouterAccesses("test").Get(ctx, "skupper-router", metav1.GetOptions{})
			_, exposureErr := api.SecuredAccesses("test").Get(ctx, "skupper-router", metav1.GetOptions{})
			if defaultAccess == nil || defaultAccess.IsConfigured() == edge || (edge && !apierrors.IsNotFound(exposureErr)) || (!edge && exposureErr != nil) {
				return false
			}
			if defaultAccess.FindRole("edge") == nil || defaultAccess.FindRole("inter-router") == nil {
				return false
			}
			connector := config.Connectors["upstream"]
			if edge {
				return connector.Role == "edge" && connector.Host == "edge.example"
			}
			return connector.Role == "inter-router" && connector.Host == "interior.example"
		})
	}
	check(false)
	for _, edge := range []bool{true, false} {
		current, err := api.Sites("test").Get(ctx, definition.Name, metav1.GetOptions{})
		assert.NilError(t, err)
		current.Spec.Edge = edge
		_, err = api.Sites("test").Update(ctx, current, metav1.UpdateOptions{})
		assert.NilError(t, err)
		check(edge)
	}
	for _, tc := range cases {
		access, err := api.RouterAccesses("test").Get(ctx, tc.name, metav1.GetOptions{})
		assert.NilError(t, err)
		assert.DeepEqual(t, access.Spec.Roles, tc.roles)
	}
}

func TestSiteScopeEdgeDefaultAccess(t *testing.T) {
	for _, accessType := range []string{"", "none", "local", "default"} {
		t.Run("linkAccess="+accessType, func(t *testing.T) {
			ctx := context.Background()
			clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{
				f.site("site", "test", accessType, false, true), f.listener("listener", "test", "frontend", 8080),
			}, "")
			assert.NilError(t, err)
			h := newSiteScopeTest(t, clients)
			assert.NilError(t, h.run())
			api := clients.Skupper.SkupperV2alpha1()
			requested := accessType != "" && accessType != "none"
			current, err := api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Equal(t, meta.IsStatusConditionTrue(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED), !requested)
			if requested {
				assert.Assert(t, strings.Contains(current.Status.Message, "spec.linkAccess"))
			}
			listener, err := api.Listeners("test").Get(ctx, "listener", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Assert(t, listener.IsConfigured())
			accesses, err := api.RouterAccesses("test").List(ctx, metav1.ListOptions{})
			assert.NilError(t, err)
			assert.Equal(t, len(accesses.Items), 0)
			exposures, err := api.SecuredAccesses("test").List(ctx, metav1.ListOptions{})
			assert.NilError(t, err)
			assert.Equal(t, len(exposures.Items), 0)
			for range 3 {
				assert.NilError(t, h.run(), "stable policy diagnostics must not return retry errors")
			}
		})
	}
}

func TestRoutingSiteAccessFailureIsolation(t *testing.T) {
	ctx := context.Background()
	clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{
		f.site("site", "test", "none", false, false),
		f.listener("listener", "test", "frontend", 8080),
		f.connectorWithSelector("connector", "test", "app=absent", 8080),
		f.routerAccess("custom", "test", "local", "missing-tls", false, "", f.role("edge", 45672)),
	}, "")
	assert.NilError(t, err)
	clients.Skupper.(*skupperfake.Clientset).PrependReactor("create", "securedaccesses", func(action k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(action.GetResource().GroupResource(), "custom", errors.New("denied exposure"))
	})
	metrics := &routingMetrics{}
	c, _ := routingController(t, clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}}, watchers.WithMetricsProvider(metrics))
	api := clients.Skupper.SkupperV2alpha1()
	routingUntil(t, c, "Access failure is returned for retry without blocking Listener realization", func() bool {
		l, _ := api.Listeners("test").Get(ctx, "listener", metav1.GetOptions{})
		s, _ := api.Sites("test").Get(ctx, "site", metav1.GetOptions{})
		return l != nil && s != nil && metrics.siteRetries.Load() != 0 && meta.IsStatusConditionTrue(l.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED) && strings.Contains(s.Status.Message, "denied exposure")
	})
	connector, err := api.Connectors("test").Get(ctx, "connector", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, meta.FindStatusCondition(connector.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED).Message, "No matches for selector")
	access, err := api.RouterAccesses("test").Get(ctx, "custom", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, meta.FindStatusCondition(access.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED).Message, "TLS credentials secret \"missing-tls\" not found")
	cm, err := clients.Kube.CoreV1().ConfigMaps("test").Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.NilError(t, err)
	config, err := kubeqdr.GetRouterConfigFromConfigMap(cm)
	assert.NilError(t, err)
	_, present := config.Bridges.TcpListeners["listener/listener"]
	assert.Assert(t, present, "unrelated Access refusal must not suppress routing")
}

func TestSiteScopeCertificateOwnership(t *testing.T) {
	owner := metav1.OwnerReference{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: "site", UID: "site-uid"}
	replaced := owner
	replaced.UID = "previous-site-uid"
	for _, test := range []struct {
		name   string
		owners []metav1.OwnerReference
		access bool
	}{
		{name: "unowned"},
		{name: "replaced Site", owners: []metav1.OwnerReference{replaced}},
		{name: "co-owned", owners: []metav1.OwnerReference{owner, replaced}},
		{name: "Access aggregate marker", owners: []metav1.OwnerReference{owner}, access: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			definition := &skupperv2alpha1.Site{ObjectMeta: metav1.ObjectMeta{Name: "site", Namespace: "test", UID: owner.UID}}
			certificate := &skupperv2alpha1.Certificate{ObjectMeta: metav1.ObjectMeta{Name: "skupper-site-ca", Namespace: "test", UID: "cert-uid", ResourceVersion: "1", OwnerReferences: test.owners,
				Annotations: map[string]string{"internal.skupper.io/controlled": "true"}}, Spec: skupperv2alpha1.CertificateSpec{Signing: true, Subject: "existing"}}
			if test.access {
				certificate.Annotations["internal.skupper.io/secured-access-certificate"] = "true"
			}
			clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{definition, certificate, f.listener("listener", "test", "frontend", 8080)}, "")
			assert.NilError(t, err)
			h := newSiteScopeTest(t, clients)
			assert.ErrorContains(t, h.run(), "Certificate skupper-site-ca has conflicting ownership")
			current, err := clients.Skupper.SkupperV2alpha1().Sites("test").Get(ctx, "site", metav1.GetOptions{})
			assert.NilError(t, err)
			condition := meta.FindStatusCondition(current.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED)
			assert.Assert(t, condition != nil && condition.Status == metav1.ConditionFalse)
			assert.Assert(t, strings.Contains(condition.Message, "Certificate skupper-site-ca has conflicting ownership"))
			actual, err := clients.Skupper.SkupperV2alpha1().Certificates("test").Get(ctx, certificate.Name, metav1.GetOptions{})
			assert.NilError(t, err)
			assert.DeepEqual(t, actual.Spec, certificate.Spec)
			assert.DeepEqual(t, actual.OwnerReferences, certificate.OwnerReferences)
			_, err = clients.Kube.CoreV1().Services("test").Get(ctx, "frontend", metav1.GetOptions{})
			assert.NilError(t, err, "Certificate refusal must not discard independent infrastructure work")
		})
	}
}

// Count scope runs to detect unnecessary queueing even when plans produce no writes.
func TestRoutingSecretDependencyFilter(t *testing.T) {
	clients, err := fakeclient.NewFakeClient("test", nil, nil, "")
	assert.NilError(t, err)
	metrics := &routingMetrics{}
	c, err := NewController(clients, routingConfig(&securedaccess.Config{}), watchers.WithMetricsProvider(metrics))
	assert.NilError(t, err)
	defer c.eventProcessor.Stop()
	c.namespaces.recover()
	informer := cache.NewSharedIndexInformer(&cache.ListWatch{}, &skupperv2alpha1.Certificate{}, 0, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})
	c.certificateWatcher = watchers.NewResourceWatcher[*skupperv2alpha1.Certificate](nil, skupperv2alpha1.SchemeGroupVersion, informer)
	for _, cert := range []*skupperv2alpha1.Certificate{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "dependent"}, Spec: skupperv2alpha1.CertificateSpec{Ca: "ca", Subject: "server"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "signing"}, Spec: skupperv2alpha1.CertificateSpec{Signing: true, Ca: "ca", Subject: "self"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: "unrelated"}, Spec: skupperv2alpha1.CertificateSpec{Ca: "another-ca", Subject: "other"}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "dependent"}, Spec: skupperv2alpha1.CertificateSpec{Ca: "ca", Subject: "other"}},
	} {
		assert.NilError(t, informer.GetStore().Add(cert))
	}
	c.eventProcessor.TestProcessAll()
	before := metrics.certificate.Load()
	assert.NilError(t, c.secretChanged("test/ca", nil))
	c.eventProcessor.TestProcessAll()
	assert.Equal(t, metrics.certificate.Load()-before, int64(2), "only the same-name scope and test/dependent wake")
}
func TestRoutingAccessNamespaceControl(t *testing.T) {
	ctx := context.Background()
	access := func(namespace string) *skupperv2alpha1.SecuredAccess {
		return &skupperv2alpha1.SecuredAccess{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "edge", UID: types.UID(namespace)},
			Spec: skupperv2alpha1.SecuredAccessSpec{AccessType: "local", Ports: []skupperv2alpha1.SecuredAccessPort{{Name: "alpha", Port: 8080}}}}
	}
	foreign := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: namespaceConfigName}, Data: map[string]string{controllerSettingKey: "elsewhere/controller"}}
	clients, err := fakeclient.NewFakeClient("test", []runtime.Object{foreign}, []runtime.Object{access("test"), access("other")}, "")
	assert.NilError(t, err)
	metrics := &routingMetrics{}
	c, _ := routingController(t, clients, &securedaccess.Config{EnabledAccessTypes: []string{"local"}}, watchers.WithMetricsProvider(metrics), func(p *watchers.EventProcessor) { p.SetResync(0); p.SetResyncShort(0) })
	routingUntil(t, c, "controlled Access becomes ready in cache", func() bool {
		current, _ := c.accessCaches.Accesses.Get("test/edge")
		return current != nil && current.IsReady()
	})
	// Informer listeners deliver asynchronously; count only after a quiet period.
	settle := func() {
		last, quiet := int64(-1), 0
		routingUntil(t, c, "Access scope runs settle", func() bool {
			if n := metrics.access.Load(); n != last {
				last, quiet = n, 0
			} else {
				quiet++
			}
			return quiet >= 10
		})
	}
	wake := func(description string, create func() error, key string, runs int64) {
		t.Helper()
		settle()
		before := metrics.access.Load()
		assert.NilError(t, create())
		routingUntil(t, c, description, func() bool {
			svc, _ := c.accessCaches.Services.Get(key)
			gw, _ := c.accessCaches.Gateways.Get(key)
			return svc != nil || gw != nil
		})
		settle()
		assert.Equal(t, metrics.access.Load()-before, runs, description)
	}
	service := func(namespace string) func() error {
		return func() error {
			_, err := clients.Kube.CoreV1().Services(namespace).Create(ctx, &corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "unrelated"}}, metav1.CreateOptions{})
			return err
		}
	}
	wake("uncontrolled namespace event", service("other"), "other/unrelated", 0)
	wake("controlled namespace event", service("test"), "test/unrelated", 1)
	gateway := &unstructured.Unstructured{}
	gateway.SetAPIVersion("gateway.networking.k8s.io/v1")
	gateway.SetKind("Gateway")
	gateway.SetNamespace("controller")
	gateway.SetName("skupper")
	wake("global Gateway event", func() error {
		_, err := clients.Dynamic.Resource(resource.GatewayResource()).Namespace("controller").Create(ctx, gateway, metav1.CreateOptions{})
		return err
	}, "controller/skupper", 1)
	current, err := clients.Skupper.SkupperV2alpha1().SecuredAccesses("other").Get(ctx, "edge", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, len(current.Status.Conditions), 0, "uncontrolled Access is never reconciled")
}
