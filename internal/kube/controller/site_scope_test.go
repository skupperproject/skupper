package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	skuppertypes "github.com/skupperproject/skupper/api/types"
	internalclient "github.com/skupperproject/skupper/internal/kube/client"
	fakeclient "github.com/skupperproject/skupper/internal/kube/client/fake"
	kubeqdr "github.com/skupperproject/skupper/internal/kube/qdr"
	"github.com/skupperproject/skupper/internal/kube/site"
	"github.com/skupperproject/skupper/internal/kube/site/labels"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	"github.com/skupperproject/skupper/internal/qdr"
	api "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	skupperfake "github.com/skupperproject/skupper/pkg/generated/client/clientset/versioned/fake"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/cache"
)

// Supply synchronized observations for direct scope-handler tests.
type syncedSiteInformer struct{ cache.SharedIndexInformer }

func (syncedSiteInformer) HasSynced() bool { return true }
func (syncedSiteInformer) IsStopped() bool { return false }

type siteScopeTest struct {
	t          *testing.T
	clients    *internalclient.KubeClient
	scope      *site.Scope
	parameters site.SnapshotParameters
	pods       map[site.PodSubscription][]*corev1.Pod
	observe    []func()
}

func siteTestWatcher[T runtime.Object](h *siteScopeTest, tracker k8stesting.ObjectTracker, gv schema.GroupVersion, kind string) *watchers.ResourceWatcher[T] {
	informer := syncedSiteInformer{cache.NewSharedIndexInformer(&cache.ListWatch{}, nil, 0, cache.Indexers{cache.NamespaceIndex: cache.MetaNamespaceIndexFunc})}
	gvr, _ := meta.UnsafeGuessKindToResource(gv.WithKind(kind))
	h.observe = append(h.observe, func() {
		list, err := tracker.List(gvr, gv.WithKind(kind), "")
		assert.NilError(h.t, err)
		objects, err := meta.ExtractList(list)
		assert.NilError(h.t, err)
		values := make([]interface{}, len(objects))
		for i, object := range objects {
			values[i] = object.DeepCopyObject()
		}
		assert.NilError(h.t, informer.GetStore().Replace(values, ""))
	})
	return watchers.NewResourceWatcher[T](nil, gv, informer)
}

func newSiteScopeTest(t *testing.T, clients *internalclient.KubeClient) *siteScopeTest {
	t.Helper()
	enableSSA(clients)
	h := &siteScopeTest{t: t, clients: clients, pods: map[site.PodSubscription][]*corev1.Pod{},
		parameters: site.SnapshotParameters{SourcesControlled: map[string]bool{}, AccessTypes: map[string]bool{"local": true, "loadbalancer": true, "ingress-nginx": true}}}
	skupper := clients.Skupper.(*skupperfake.Clientset).Tracker()
	kube := clients.Kube.(*kubefake.Clientset).Tracker()
	native := clients.Dynamic.(*dynamicfake.FakeDynamicClient).Tracker()
	w := &site.ScopeCaches{
		Sites:             siteTestWatcher[*api.Site](h, skupper, api.SchemeGroupVersion, "Site"),
		Listeners:         siteTestWatcher[*api.Listener](h, skupper, api.SchemeGroupVersion, "Listener"),
		MultiKeyListeners: siteTestWatcher[*api.MultiKeyListener](h, skupper, api.SchemeGroupVersion, "MultiKeyListener"),
		Connectors:        siteTestWatcher[*api.Connector](h, skupper, api.SchemeGroupVersion, "Connector"),
		Links:             siteTestWatcher[*api.Link](h, skupper, api.SchemeGroupVersion, "Link"),
		RouterAccesses:    siteTestWatcher[*api.RouterAccess](h, skupper, api.SchemeGroupVersion, "RouterAccess"),
		Accesses:          siteTestWatcher[*api.SecuredAccess](h, skupper, api.SchemeGroupVersion, "SecuredAccess"),
		Certificates:      siteTestWatcher[*api.Certificate](h, skupper, api.SchemeGroupVersion, "Certificate"),
		Attached:          siteTestWatcher[*api.AttachedConnector](h, skupper, api.SchemeGroupVersion, "AttachedConnector"),
		Bindings:          siteTestWatcher[*api.AttachedConnectorBinding](h, skupper, api.SchemeGroupVersion, "AttachedConnectorBinding"),
		Tokens:            siteTestWatcher[*api.AccessToken](h, skupper, api.SchemeGroupVersion, "AccessToken"),
		Services:          siteTestWatcher[*corev1.Service](h, kube, corev1.SchemeGroupVersion, "Service"),
		Secrets:           siteTestWatcher[*corev1.Secret](h, kube, corev1.SchemeGroupVersion, "Secret"),
		ConfigMaps:        watchers.Inventory[*corev1.ConfigMap]{siteTestWatcher[*corev1.ConfigMap](h, kube, corev1.SchemeGroupVersion, "ConfigMap")},
		Pods:              func(site.Snapshot) (map[site.PodSubscription][]*corev1.Pod, error) { return h.pods, nil },
		Native:            map[schema.GroupVersionResource]watchers.Inventory[*unstructured.Unstructured]{},
	}
	for _, kind := range []struct{ group, kind string }{{"apps", "Deployment"}, {"", "ServiceAccount"}, {"rbac.authorization.k8s.io", "Role"}, {"rbac.authorization.k8s.io", "RoleBinding"}} {
		gv := schema.GroupVersion{Group: kind.group, Version: "v1"}
		gvr, _ := meta.UnsafeGuessKindToResource(gv.WithKind(kind.kind))
		w.Native[gvr] = watchers.Inventory[*unstructured.Unstructured]{siteTestWatcher[*unstructured.Unstructured](h, native, gv, kind.kind)}
	}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	h.scope = &site.Scope{Caches: w, Clients: clients, Stop: stop, Controlled: func(string) bool { return true },
		Parameters: func(string) site.SnapshotParameters { return h.parameters }}
	return h
}

// API writes become observations only at an explicit reconciliation boundary.
func (h *siteScopeTest) run() error {
	h.t.Helper()
	for _, observe := range h.observe {
		observe()
	}
	return h.scope.Handle(watchers.ResourceChange{Key: h.clients.Namespace})
}

func (h *siteScopeTest) restart() {
	previous := h.scope
	h.scope = &site.Scope{Caches: previous.Caches, Clients: previous.Clients, Stop: previous.Stop,
		Controlled: previous.Controlled, Parameters: previous.Parameters}
}

func (h *siteScopeTest) config(name string) *qdr.RouterConfig {
	h.t.Helper()
	cm, err := h.clients.Kube.CoreV1().ConfigMaps(h.clients.Namespace).Get(context.Background(), name, metav1.GetOptions{})
	assert.NilError(h.t, err)
	config, err := kubeqdr.GetRouterConfigFromConfigMap(cm)
	assert.NilError(h.t, err)
	return config
}

func TestSiteScopeDefinitionOnlyFanout(t *testing.T) {
	clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{f.listener("listener", "test", "frontend", 8080)}, "")
	assert.NilError(t, err)
	h := newSiteScopeTest(t, clients)
	for _, observe := range h.observe {
		observe()
	}
	processor := watchers.NewEventProcessor("test", clients)
	t.Cleanup(processor.Stop)
	namespaces := newNamespaceConfig("controller", false, nil)
	namespaces.watcher = h.scope.Caches.ConfigMaps[0]
	c := &Controller{siteScope: h.scope, siteCaches: h.scope.Caches, eventProcessor: processor, namespaces: namespaces}
	c.enqueueAllSites()
	processor.TestProcessAll()
	current, err := clients.Skupper.SkupperV2alpha1().Listeners("test").Get(context.Background(), "listener", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, current.Status.Message, "No active site in namespace")
}

func TestSiteScopeListenerIncumbency(t *testing.T) {
	for _, incumbentMulti := range []bool{false, true} {
		for _, contenderMulti := range []bool{false, true} {
			t.Run(fmt.Sprintf("multi incumbent=%t contender=%t", incumbentMulti, contenderMulti), func(t *testing.T) {
				ctx := context.Background()
				clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{f.site("site", "test", "none", false, false)}, "")
				assert.NilError(t, err)
				h := newSiteScopeTest(t, clients)
				api := clients.Skupper.SkupperV2alpha1()
				add := func(name string, multi bool) {
					if multi {
						_, err = api.MultiKeyListeners("test").Create(ctx, f.multiKeyListener(name, "test", "shared", 8080), metav1.CreateOptions{})
					} else {
						_, err = api.Listeners("test").Create(ctx, f.listener(name, "test", "shared", 8080), metav1.CreateOptions{})
					}
					assert.NilError(t, err)
				}
				add("z-incumbent", incumbentMulti)
				assert.NilError(t, h.run())
				add("a-contender", contenderMulti)
				check := func(name string, multi bool) {
					t.Helper()
					assert.NilError(t, h.run())
					service, err := clients.Kube.CoreV1().Services("test").Get(ctx, "shared", metav1.GetOptions{})
					assert.NilError(t, err)
					assert.Equal(t, len(service.Spec.Ports), 1)
					port, endpoint := name, "listener/"+name
					if multi {
						port, endpoint = "multiaddress-"+name, "multiAddress/"+name
					}
					assert.Equal(t, service.Spec.Ports[0].Name, port)
					config := h.config("skupper-router")
					assert.Equal(t, len(config.Bridges.TcpListeners), 1)
					assert.Assert(t, config.Bridges.TcpListeners[endpoint].Port != "")
					ordinary, err := api.Listeners("test").List(ctx, metav1.ListOptions{})
					assert.NilError(t, err)
					for _, l := range ordinary.Items {
						assert.Equal(t, l.IsConfigured(), l.Name == name)
					}
					multiple, err := api.MultiKeyListeners("test").List(ctx, metav1.ListOptions{})
					assert.NilError(t, err)
					for _, l := range multiple.Items {
						assert.Equal(t, meta.IsStatusConditionTrue(l.Status.Conditions, "Configured"), l.Name == name)
					}
				}
				check("z-incumbent", incumbentMulti)
				if incumbentMulti {
					current, err := api.MultiKeyListeners("test").Get(ctx, "z-incumbent", metav1.GetOptions{})
					assert.NilError(t, err)
					current.Spec.Strategy.Priority.RoutingKeys = []string{"changed-route"}
					_, err = api.MultiKeyListeners("test").Update(ctx, current, metav1.UpdateOptions{})
					assert.NilError(t, err)
				} else {
					current, err := api.Listeners("test").Get(ctx, "z-incumbent", metav1.GetOptions{})
					assert.NilError(t, err)
					current.Spec.RoutingKey = "changed-route"
					_, err = api.Listeners("test").Update(ctx, current, metav1.UpdateOptions{})
					assert.NilError(t, err)
				}
				check("z-incumbent", incumbentMulti)
				assert.NilError(t, clients.Kube.CoreV1().Services("test").Delete(ctx, "shared", metav1.DeleteOptions{}))
				h.restart()
				check("z-incumbent", incumbentMulti)
				assert.NilError(t, clients.Kube.CoreV1().ConfigMaps("test").Delete(ctx, "skupper-router", metav1.DeleteOptions{}))
				h.restart()
				check("z-incumbent", incumbentMulti)
				if incumbentMulti {
					assert.NilError(t, api.MultiKeyListeners("test").Delete(ctx, "z-incumbent", metav1.DeleteOptions{}))
				} else {
					assert.NilError(t, api.Listeners("test").Delete(ctx, "z-incumbent", metav1.DeleteOptions{}))
				}
				check("a-contender", contenderMulti)
			})
		}
	}
}

func TestSiteScopeServiceOwnership(t *testing.T) {
	for _, ownership := range []string{"foreign", "replacement", "co-owned", "current without markers"} {
		t.Run(ownership, func(t *testing.T) {
			ctx := context.Background()
			definition := f.site("site", "test", "none", false, false)
			service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "test"}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Port: 9090}}}}
			owner := metav1.OwnerReference{APIVersion: api.SchemeGroupVersion.String(), Kind: "Site", Name: definition.Name, UID: definition.UID}
			if ownership != "foreign" {
				service.OwnerReferences = []metav1.OwnerReference{owner}
			}
			if ownership == "replacement" {
				service.OwnerReferences[0].UID = "old-site"
			}
			if ownership == "co-owned" {
				service.OwnerReferences = append(service.OwnerReferences, metav1.OwnerReference{Kind: "Other", Name: "other", UID: "other"})
			}
			clients, err := fakeclient.NewFakeClient("test", []runtime.Object{service}, []runtime.Object{definition, f.listener("listener", "test", "shared", 8080)}, "")
			assert.NilError(t, err)
			h := newSiteScopeTest(t, clients)
			runErr := h.run()
			if ownership == "replacement" {
				assert.ErrorContains(t, runErr, "absent Site")
			} else {
				assert.NilError(t, runErr)
			}
			current, err := clients.Skupper.SkupperV2alpha1().Listeners("test").Get(ctx, "listener", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Equal(t, current.IsConfigured(), ownership == "current without markers")
			actual, err := clients.Kube.CoreV1().Services("test").Get(ctx, "shared", metav1.GetOptions{})
			assert.NilError(t, err)
			if ownership != "current without markers" {
				assert.DeepEqual(t, actual.Spec, service.Spec)
				assert.DeepEqual(t, actual.OwnerReferences, service.OwnerReferences)
				return
			}
			assert.Assert(t, slices.ContainsFunc(actual.Spec.Ports, func(port corev1.ServicePort) bool { return port.Port == 8080 && port.Name == "listener" }))
			assert.Equal(t, actual.Labels["internal.skupper.io/listener"], "listener")
			assert.NilError(t, clients.Skupper.SkupperV2alpha1().Listeners("test").Delete(ctx, "listener", metav1.DeleteOptions{}))
			h.restart()
			assert.NilError(t, h.run())
			_, err = clients.Kube.CoreV1().Services("test").Get(ctx, "shared", metav1.GetOptions{})
			assert.Assert(t, apierrors.IsNotFound(err))
		})
	}
}

func siteScopeConfigMap(t *testing.T, definition *api.Site, name string, config *qdr.RouterConfig) *corev1.ConfigMap {
	t.Helper()
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: definition.Namespace,
		Labels:          map[string]string{"internal.skupper.io/router-config": ""},
		OwnerReferences: []metav1.OwnerReference{{APIVersion: api.SchemeGroupVersion.String(), Kind: "Site", Name: definition.Name, UID: definition.UID}}}}
	assert.NilError(t, (kubeqdr.ConfigMapWriter{}).WriteConfigMap(config, cm))
	return cm
}

func TestSiteScopeInterruptedTLSRecovery(t *testing.T) {
	ctx := context.Background()
	definition := f.site("site", "test", "none", true, false)
	definition.Status.Network = []api.SiteRecord{{Services: []api.ServiceRecord{{RoutingKey: "per-target.zebra", Connectors: []string{"remote"}}}}}
	config := qdr.InitialConfig("existing-router", string(definition.UID), "old", false, 3)
	for endpoint, port := range map[string]string{"listener/regular": "2401", "multiAddress/priority": "2402", "listener/named@zebra": "2403"} {
		config.Bridges.TcpListeners[endpoint] = qdr.TcpEndpoint{Name: endpoint, Port: port}
	}
	config.Bridges.TcpListeners["listener/named@zebra"] = qdr.TcpEndpoint{Name: "listener/named@zebra", Address: "per-target.zebra", Port: "2403"}
	secondary := qdr.InitialConfig("existing-secondary", string(definition.UID), "old", false, 3)
	secondary.Bridges.TcpListeners["listener/regular"] = qdr.TcpEndpoint{Name: "listener/regular", Port: "2411"}
	config.SslProfiles["credentials-profile"] = qdr.SslProfile{Name: "credentials-profile", Ordinal: 7, OldestValidOrdinal: 6}
	credential := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "test", Annotations: map[string]string{
		"internal.skupper.io/tls-profile-context": `[{"profileName":"credentials-profile","ordinal":8}]`,
	}}, Data: map[string][]byte{"ca.crt": []byte("public-ca")}}
	named := f.listener("named", "test", "unused", 81)
	named.Spec.RoutingKey, named.Spec.ExposePodsByName = "per-target", true
	link := &api.Link{ObjectMeta: metav1.ObjectMeta{Name: "upstream", Namespace: "test"}, Spec: api.LinkSpec{TlsCredentials: "credentials", Endpoints: []api.Endpoint{{Name: "inter-router", Host: "remote.example", Port: "55671"}}}}
	clients, err := fakeclient.NewFakeClient("test", []runtime.Object{credential, siteScopeConfigMap(t, definition, "skupper-router", &config), siteScopeConfigMap(t, definition, "skupper-router-2", &secondary)}, []runtime.Object{
		definition, f.listener("regular", "test", "application", 80), named, f.multiKeyListener("priority", "test", "priority", 82), link,
		f.routerAccess("access", "test", "local", "", false, "", f.role("inter-router", 55671)),
	}, "")
	assert.NilError(t, err)
	h := newSiteScopeTest(t, clients)
	blocked := true
	clients.Kube.(*kubefake.Clientset).PrependReactor("update", "configmaps", func(k8stesting.Action) (bool, runtime.Object, error) {
		if blocked {
			return true, nil, errors.New("interrupted config write")
		}
		return false, nil, nil
	})
	assert.ErrorContains(t, h.run(), "interrupted config write")
	assert.Equal(t, h.config("skupper-router").SslProfiles["credentials-profile"].Ordinal, uint64(7))
	saved, err := clients.Kube.CoreV1().Secrets("test").Get(ctx, "credentials", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Assert(t, saved.Annotations["internal.skupper.io/tls-profile-context"] != credential.Annotations["internal.skupper.io/tls-profile-context"])
	blocked = false
	h.restart()
	assert.NilError(t, h.run())
	for _, name := range []string{"skupper-router", "skupper-router-2"} {
		current := h.config(name)
		assert.Equal(t, current.Metadata.Id, map[string]string{"skupper-router": "existing-router", "skupper-router-2": "existing-secondary"}[name])
		assert.Equal(t, current.SslProfiles["credentials-profile"].Ordinal, uint64(9))
		assert.Equal(t, current.Bridges.TcpListeners["listener/regular"].Port, "2401")
		assert.Equal(t, current.Bridges.TcpListeners["multiAddress/priority"].Port, "2402")
		assert.Equal(t, current.Bridges.TcpListeners["listener/named@zebra"].Port, "2403")
		assert.Equal(t, current.Connectors["upstream"].Host, "remote.example")
	}
	assert.Equal(t, h.config("skupper-router-2").Connectors["skupper-router"].Host, "skupper-router")
	for _, settings := range []map[string]string{{"ingress-class": "first", "custom": "keep"}, {"ingress-class": "second"}, {}, nil} {
		access, err := clients.Skupper.SkupperV2alpha1().RouterAccesses("test").Get(ctx, "access", metav1.GetOptions{})
		assert.NilError(t, err)
		access.Spec.Settings = settings
		_, err = clients.Skupper.SkupperV2alpha1().RouterAccesses("test").Update(ctx, access, metav1.UpdateOptions{})
		assert.NilError(t, err)
		assert.NilError(t, h.run())
		exposure, err := clients.Skupper.SkupperV2alpha1().SecuredAccesses("test").Get(ctx, "access", metav1.GetOptions{})
		assert.NilError(t, err)
		if len(settings) == 0 {
			settings = nil
		}
		assert.DeepEqual(t, exposure.Spec.Settings, settings)
	}
	before := h.config("skupper-router")
	h.restart()
	assert.NilError(t, h.run())
	assert.DeepEqual(t, h.config("skupper-router"), before)
	saved, err = clients.Kube.CoreV1().Secrets("test").Get(ctx, "credentials", metav1.GetOptions{})
	assert.NilError(t, err)
	var contexts []map[string]interface{}
	assert.NilError(t, json.Unmarshal([]byte(saved.Annotations["internal.skupper.io/tls-profile-context"]), &contexts))
	checksum := contexts[0]["contentSHA256"]
	for _, repair := range []struct {
		name, annotation string
		ordinal, oldest  uint64
	}{
		{"invalid JSON", "{bad", 10, 8},
		{"duplicate", fmt.Sprintf(`[{"profileName":"credentials-profile","ordinal":13,"oldestValidOrdinal":12,"contentSHA256":%q},{"profileName":"credentials-profile","ordinal":8,"oldestValidOrdinal":6,"contentSHA256":%q},{"profileName":"unrelated","ordinal":31}]`, checksum, checksum), 14, 12},
		{"invalid floor", fmt.Sprintf(`[{"profileName":"credentials-profile","ordinal":8,"oldestValidOrdinal":20,"contentSHA256":%q},{"profileName":"unrelated","ordinal":31}]`, checksum), 21, 20},
	} {
		t.Run(repair.name, func(t *testing.T) {
			saved, err := clients.Kube.CoreV1().Secrets("test").Get(ctx, "credentials", metav1.GetOptions{})
			assert.NilError(t, err)
			saved.Annotations["internal.skupper.io/tls-profile-context"] = repair.annotation
			_, err = clients.Kube.CoreV1().Secrets("test").Update(ctx, saved, metav1.UpdateOptions{})
			assert.NilError(t, err)
			before := h.config("skupper-router")
			blocked = true
			h.restart()
			assert.ErrorContains(t, h.run(), "interrupted config write")
			assert.DeepEqual(t, h.config("skupper-router"), before)
			repaired, err := clients.Kube.CoreV1().Secrets("test").Get(ctx, "credentials", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Assert(t, repaired.Annotations["internal.skupper.io/tls-profile-context"] != repair.annotation)
			assert.DeepEqual(t, repaired.Data, saved.Data)
			assert.NilError(t, json.Unmarshal([]byte(repaired.Annotations["internal.skupper.io/tls-profile-context"]), &contexts))
			if repair.name != "invalid JSON" {
				assert.Equal(t, len(contexts), 2)
				assert.Assert(t, slices.ContainsFunc(contexts, func(entry map[string]interface{}) bool {
					return entry["profileName"] == "unrelated" && entry["ordinal"] == float64(31) && len(entry) == 2
				}))
			}
			blocked = false
			h.restart()
			assert.NilError(t, h.run())
			for _, name := range []string{"skupper-router", "skupper-router-2"} {
				profile := h.config(name).SslProfiles["credentials-profile"]
				assert.Equal(t, profile.Ordinal, repair.ordinal)
				assert.Equal(t, profile.OldestValidOrdinal, repair.oldest)
			}
			before = h.config("skupper-router")
			h.restart()
			assert.NilError(t, h.run())
			assert.DeepEqual(t, h.config("skupper-router"), before)
			settled, err := clients.Kube.CoreV1().Secrets("test").Get(ctx, "credentials", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.DeepEqual(t, settled, repaired)
		})
	}
	current, err := clients.Skupper.SkupperV2alpha1().Sites("test").Get(ctx, "site", metav1.GetOptions{})
	assert.NilError(t, err)
	current.Status.Network = nil
	_, err = clients.Skupper.SkupperV2alpha1().Sites("test").UpdateStatus(ctx, current, metav1.UpdateOptions{})
	assert.NilError(t, err)
	assert.NilError(t, h.run())
	assert.Equal(t, h.config("skupper-router").Bridges.TcpListeners["listener/named@zebra"].Port, "")
	_, err = clients.Kube.CoreV1().Services("test").Get(ctx, "zebra", metav1.GetOptions{})
	assert.Assert(t, apierrors.IsNotFound(err))
}

func TestSiteScopePodEligibility(t *testing.T) {
	ctx := context.Background()
	attached := &api.AttachedConnector{ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: "source"}, Spec: api.AttachedConnectorSpec{SiteNamespace: "test", Selector: "app=backend", Port: 8080}}
	binding := &api.AttachedConnectorBinding{ObjectMeta: metav1.ObjectMeta{Name: "remote", Namespace: "test"}, Spec: api.AttachedConnectorBindingSpec{ConnectorNamespace: "source", RoutingKey: "route", ExposePodsByName: true}}
	clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{f.site("site", "test", "none", false, false), attached, binding}, "")
	assert.NilError(t, err)
	h := newSiteScopeTest(t, clients)
	h.parameters.SourcesControlled["source"] = true
	ready := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "ready", Namespace: "source", UID: "ready", Labels: map[string]string{"app": "backend"}}, Status: corev1.PodStatus{Phase: corev1.PodRunning, PodIP: "10.2.0.7", Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	unready, deleting, pending := ready.DeepCopy(), ready.DeepCopy(), ready.DeepCopy()
	unready.Name, unready.UID, unready.Status.PodIP, unready.Status.Conditions = "unready", "unready", "10.2.0.8", nil
	deleting.Name, deleting.UID = "deleting", "deleting"
	when := metav1.NewTime(time.Unix(10, 0))
	deleting.DeletionTimestamp = &when
	pending.Name, pending.UID, pending.Status.Phase = "pending", "pending", corev1.PodPending
	h.pods[site.PodSubscription{Namespace: "source", Selector: "app=backend"}] = []*corev1.Pod{unready, deleting, pending, ready}
	h.pods[site.PodSubscription{Namespace: "source"}] = []*corev1.Pod{ready}
	skupper := clients.Skupper.SkupperV2alpha1()
	for _, phase := range []string{"ready", "include unready", "empty selector", "selector changed", "control lost", "retargeted"} {
		current, err := skupper.AttachedConnectors("source").Get(ctx, "remote", metav1.GetOptions{})
		assert.NilError(t, err)
		current.Spec.IncludeNotReadyPods = true
		switch phase {
		case "ready":
			current.Spec.IncludeNotReadyPods = false
		case "empty selector":
			current.Spec.Selector = ""
		case "selector changed":
			current.Spec.Selector = "app=other"
		case "control lost":
			current.Spec.Selector = "app=backend"
			h.parameters.SourcesControlled["source"] = false
		case "retargeted":
			h.parameters.SourcesControlled["source"] = true
			current.Spec.SiteNamespace = "elsewhere"
		}
		_, err = skupper.AttachedConnectors("source").Update(ctx, current, metav1.UpdateOptions{})
		assert.NilError(t, err)
		assert.NilError(t, h.run())
		want := map[string]int{"ready": 2, "include unready": 4}[phase]
		assert.Equal(t, len(h.config("skupper-router").Bridges.TcpConnectors), want, phase)
		actual, err := skupper.AttachedConnectors("source").Get(ctx, "remote", metav1.GetOptions{})
		assert.NilError(t, err)
		if phase == "empty selector" {
			assert.Assert(t, meta.IsStatusConditionFalse(actual.Status.Conditions, api.CONDITION_TYPE_CONFIGURED))
			assert.Equal(t, actual.Status.Message, "AttachedConnector must define a non-empty spec.selector")
		}
		if phase == "control lost" || phase == "retargeted" {
			assert.DeepEqual(t, actual.Status, current.Status)
		}
	}
}

func TestSiteScopeInfrastructure(t *testing.T) {
	ctx := context.Background()
	definition := f.site("site", "test", "default", true, false)
	clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{definition,
		&api.Connector{ObjectMeta: metav1.ObjectMeta{Name: "backend", Namespace: "test"}, Spec: api.ConnectorSpec{Host: "unreachable.example", Port: 8080, RoutingKey: "backend", Settings: map[string]string{"enable-health-check": "true"}}},
	}, "")
	assert.NilError(t, err)
	h := newSiteScopeTest(t, clients)
	metadata := labels.NewLabelsAndAnnotations("controller")
	assert.NilError(t, metadata.Update("controller/all", &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: "controller", Name: "all", Labels: map[string]string{"skupper.io/label-template": "true", "policy": "applied"}, Annotations: map[string]string{"policy": "applied"},
	}}))
	for _, entry := range []struct{ name, selector, value string }{{"a", "skupper.io/component=router", "first"}, {"z", "precedence=first", "last"}} {
		assert.NilError(t, metadata.Update("controller/"+entry.name, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "controller", Name: entry.name, Labels: map[string]string{"skupper.io/label-template": "true", "precedence": entry.value}}, Data: map[string]string{"kind": "Deployment", "labelSelector": entry.selector, "includePods": "true"}}))
	}
	h.parameters.Metadata = metadata
	h.parameters.RouterImage = skuppertypes.ImageDetails{Name: "example.invalid/router:test", PullPolicy: "IfNotPresent"}
	h.parameters.AdaptorImage = h.parameters.RouterImage
	assert.NilError(t, h.run())
	assert.Equal(t, h.config("skupper-router").Bridges.TcpConnectors["connector/backend@unreachable.example"].Host, "unreachable.example")
	deployments := clients.Dynamic.Resource(schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}).Namespace("test")
	for _, name := range []string{"skupper-router", "skupper-router-2"} {
		object, err := deployments.Get(ctx, name, metav1.GetOptions{})
		assert.NilError(t, err)
		assert.Equal(t, object.GetOwnerReferences()[0].UID, definition.UID)
		assert.Equal(t, object.GetLabels()["precedence"], "last")
		assert.Equal(t, object.GetAnnotations()["policy"], "applied")
		podLabels, _, err := unstructured.NestedStringMap(object.Object, "spec", "template", "metadata", "labels")
		assert.NilError(t, err)
		assert.Equal(t, podLabels["precedence"], "last")
	}
	service, err := clients.Kube.CoreV1().Services("test").Get(ctx, "skupper-router-local", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.Equal(t, service.Labels["policy"], "applied")
	assert.Equal(t, service.Annotations["policy"], "applied")
	for _, gvr := range []schema.GroupVersionResource{{Version: "v1", Resource: "serviceaccounts"}, {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}, {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}} {
		object, err := clients.Dynamic.Resource(gvr).Namespace("test").Get(ctx, "skupper-router", metav1.GetOptions{})
		assert.NilError(t, err)
		assert.Equal(t, object.GetLabels()["policy"], "", gvr.Resource)
		assert.Equal(t, object.GetAnnotations()["policy"], "", gvr.Resource)
	}
	roles, err := clients.Dynamic.Resource(schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}).Namespace("test").List(ctx, metav1.ListOptions{})
	assert.NilError(t, err)
	assert.Equal(t, len(roles.Items), 1)
	rules, _, err := unstructured.NestedSlice(roles.Items[0].Object, "rules")
	assert.NilError(t, err)
	assert.Assert(t, slices.ContainsFunc(rules, func(value interface{}) bool {
		rule := value.(map[string]interface{})
		return slices.Contains(rule["resources"].([]interface{}), interface{}("connectors")) && slices.Contains(rule["verbs"].([]interface{}), interface{}("watch")) &&
			slices.Contains(rule["apiGroups"].([]interface{}), interface{}("skupper.io")) &&
			slices.Contains(rule["verbs"].([]interface{}), interface{}("get")) && slices.Contains(rule["verbs"].([]interface{}), interface{}("list"))
	}))
	certificate, err := clients.Skupper.SkupperV2alpha1().Certificates("test").Get(ctx, "skupper-local-server", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.DeepEqual(t, certificate.Spec.Hosts, []string{"skupper-router-local", "skupper-router-local.test", "skupper-router-local.test.svc.cluster.local"})
	current, err := clients.Skupper.SkupperV2alpha1().Sites("test").Get(ctx, "site", metav1.GetOptions{})
	assert.NilError(t, err)
	current.Spec.ServiceAccount = "external-sa"
	_, err = clients.Skupper.SkupperV2alpha1().Sites("test").Update(ctx, current, metav1.UpdateOptions{})
	assert.NilError(t, err)
	assert.NilError(t, h.run())
	deployment, err := deployments.Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.NilError(t, err)
	sa, _, err := unstructured.NestedString(deployment.Object, "spec", "template", "spec", "serviceAccount")
	assert.NilError(t, err)
	assert.Equal(t, sa, "external-sa")
	current, err = clients.Skupper.SkupperV2alpha1().Sites("test").Get(ctx, "site", metav1.GetOptions{})
	assert.NilError(t, err)
	current.Spec.Settings = map[string]string{"router-logging": "debug"}
	_, err = clients.Skupper.SkupperV2alpha1().Sites("test").Update(ctx, current, metav1.UpdateOptions{})
	assert.NilError(t, err)
	assert.NilError(t, h.run())
	after, err := deployments.Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.DeepEqual(t, after.Object, deployment.Object)
	accesses := clients.Skupper.SkupperV2alpha1().RouterAccesses("test")
	access, err := accesses.Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.NilError(t, err)
	access.OwnerReferences[0].UID = "deleted-site"
	_, err = accesses.Update(ctx, access, metav1.UpdateOptions{})
	assert.NilError(t, err)
	assert.ErrorContains(t, h.run(), "name is occupied")
	retained, err := accesses.Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.NilError(t, err)
	assert.DeepEqual(t, retained.OwnerReferences, access.OwnerReferences)
}

func TestSiteScopeDurableOwner(t *testing.T) {
	for _, anchor := range []struct{ group, kind, name string }{
		{"", "ConfigMap", "skupper-router-2"}, {"apps", "Deployment", "skupper-router-2"},
		{"", "ServiceAccount", "skupper-router"}, {"rbac.authorization.k8s.io", "Role", "skupper-router"}, {"rbac.authorization.k8s.io", "RoleBinding", "skupper-router"},
	} {
		t.Run(anchor.kind, func(t *testing.T) {
			ctx := context.Background()
			a, b := f.site("a", "test", "none", false, false), f.site("b", "test", "none", true, false)
			config := qdr.InitialConfig("surviving", string(b.UID), "old", false, 3)
			cm := siteScopeConfigMap(t, b, anchor.name, &config)
			var seed runtime.Object = cm
			if anchor.kind != "ConfigMap" {
				object := &unstructured.Unstructured{}
				object.SetGroupVersionKind(schema.GroupVersionKind{Group: anchor.group, Version: "v1", Kind: anchor.kind})
				object.SetName(anchor.name)
				object.SetNamespace("test")
				object.SetUID("anchor")
				object.SetResourceVersion("1")
				object.SetOwnerReferences(cm.OwnerReferences)
				seed = object
			}
			clients, err := fakeclient.NewFakeClient("test", []runtime.Object{seed}, []runtime.Object{a, b}, "")
			assert.NilError(t, err)
			h := newSiteScopeTest(t, clients)
			api := clients.Skupper.SkupperV2alpha1()
			b, err = api.Sites("test").Get(ctx, "b", metav1.GetOptions{})
			assert.NilError(t, err)
			replacement := b.DeepCopy()
			replacement.UID = types.UID("replacement")
			_, err = api.Sites("test").Update(ctx, replacement, metav1.UpdateOptions{})
			assert.NilError(t, err)
			assert.ErrorContains(t, h.run(), "absent Site b")
			_, err = api.Sites("test").Update(ctx, b, metav1.UpdateOptions{})
			assert.NilError(t, err)
			assert.NilError(t, h.run())
			chosen, err := api.Sites("test").Get(ctx, "b", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Assert(t, meta.IsStatusConditionTrue(chosen.Status.Conditions, "Configured"))
			inactive, err := api.Sites("test").Get(ctx, "a", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Equal(t, string(inactive.Status.StatusType), "Error")
			assert.Equal(t, inactive.Status.Message, "An active site already exists in the namespace (b)")
			chosen.UID = types.UID("replacement")
			_, err = api.Sites("test").Update(ctx, chosen, metav1.UpdateOptions{})
			assert.NilError(t, err)
			h.restart()
			assert.Assert(t, h.run() != nil, "replacement must not steal old infrastructure")
			actual, err := clients.Kube.CoreV1().ConfigMaps("test").Get(ctx, "skupper-router", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Equal(t, actual.OwnerReferences[0].UID, b.UID)
		})
	}
}

func TestSiteScopeEdgeTransitions(t *testing.T) {
	ctx := context.Background()
	definition := f.site("site", "test", "none", false, true)
	access := f.routerAccess("access", "test", "local", "", false, "", f.role("inter-router", 1024), f.role("edge", 1026))
	link := &api.Link{ObjectMeta: metav1.ObjectMeta{Name: "upstream", Namespace: "test"}, Spec: api.LinkSpec{TlsCredentials: "credentials", Endpoints: []api.Endpoint{{Name: "inter-router", Host: "interior.example", Port: "55671"}, {Name: "edge", Host: "edge.example", Port: "45671"}}}}
	clients, err := fakeclient.NewFakeClient("test", []runtime.Object{&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "test"}, Data: map[string][]byte{"ca.crt": []byte("public-ca")}}}, []runtime.Object{
		definition, access, link, f.listener("first", "test", "first", 80), f.listener("second", "test", "second", 81),
	}, "")
	assert.NilError(t, err)
	h := newSiteScopeTest(t, clients)
	skupper := clients.Skupper.SkupperV2alpha1()
	ports := map[string]string{}
	for _, edge := range []bool{true, false, true} {
		current, err := skupper.Sites("test").Get(ctx, "site", metav1.GetOptions{})
		assert.NilError(t, err)
		current.Spec.Edge = edge
		_, err = skupper.Sites("test").Update(ctx, current, metav1.UpdateOptions{})
		assert.NilError(t, err)
		h.restart()
		assert.NilError(t, h.run())
		config := h.config("skupper-router")
		assert.Equal(t, config.Metadata.Mode == "edge", edge)
		assert.Equal(t, config.Connectors["upstream"].Host, map[bool]string{true: "edge.example", false: "interior.example"}[edge])
		actual, err := skupper.RouterAccesses("test").Get(ctx, "access", metav1.GetOptions{})
		assert.NilError(t, err)
		assert.Equal(t, actual.IsConfigured(), !edge)
		assert.DeepEqual(t, actual.Spec.Roles, access.Spec.Roles)
		for _, name := range []string{"access-inter-router", "access-edge"} {
			_, present := config.Listeners[name]
			assert.Equal(t, present, !edge)
		}
		for name, listener := range config.Bridges.TcpListeners {
			assert.Assert(t, listener.Port != "1024" && listener.Port != "1026")
			if port, known := ports[name]; known {
				assert.Equal(t, listener.Port, port)
			}
			ports[name] = listener.Port
		}
	}
	current, err := skupper.Links("test").Get(ctx, "upstream", metav1.GetOptions{})
	assert.NilError(t, err)
	current.Spec.Endpoints = current.Spec.Endpoints[:1]
	_, err = skupper.Links("test").Update(ctx, current, metav1.UpdateOptions{})
	assert.NilError(t, err)
	assert.NilError(t, h.run())
	_, present := h.config("skupper-router").Connectors["upstream"]
	assert.Assert(t, !present, "edge router must withdraw an inter-router-only link")
}

func TestSiteScopeConfigPublicationBeforeRollout(t *testing.T) {
	ctx := context.Background()
	clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{f.site("site", "test", "none", false, false)}, "")
	assert.NilError(t, err)
	h := newSiteScopeTest(t, clients)
	gvr := schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"}
	fail := true
	clients.Kube.(*kubefake.Clientset).PrependReactor("*", "configmaps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if fail && (action.GetVerb() == "create" || action.GetVerb() == "update") {
			return true, nil, errors.New("configuration publication unavailable")
		}
		return false, nil, nil
	})
	assert.Assert(t, h.run() != nil)
	_, err = clients.Dynamic.Resource(gvr).Namespace("test").Get(ctx, "skupper-router", metav1.GetOptions{})
	assert.Assert(t, apierrors.IsNotFound(err), "startup must wait for configuration")
	fail = false
	assert.NilError(t, h.run())
	for _, edge := range []bool{true, false} {
		before, err := clients.Dynamic.Resource(gvr).Namespace("test").Get(ctx, "skupper-router", metav1.GetOptions{})
		assert.NilError(t, err)
		definition, err := clients.Skupper.SkupperV2alpha1().Sites("test").Get(ctx, "site", metav1.GetOptions{})
		assert.NilError(t, err)
		definition.Spec.Edge = edge
		_, err = clients.Skupper.SkupperV2alpha1().Sites("test").Update(ctx, definition, metav1.UpdateOptions{})
		assert.NilError(t, err)
		fail = true
		assert.Assert(t, h.run() != nil)
		after, err := clients.Dynamic.Resource(gvr).Namespace("test").Get(ctx, "skupper-router", metav1.GetOptions{})
		assert.NilError(t, err)
		assert.DeepEqual(t, after.Object, before.Object)
		assert.Equal(t, h.config("skupper-router").Metadata.Mode == "edge", !edge)
		fail = false
		h.restart()
		assert.NilError(t, h.run())
		assert.Equal(t, h.config("skupper-router").Metadata.Mode == "edge", edge)
		after, err = clients.Dynamic.Resource(gvr).Namespace("test").Get(ctx, "skupper-router", metav1.GetOptions{})
		assert.NilError(t, err)
		oldDigest, _, err := unstructured.NestedString(before.Object, "spec", "template", "metadata", "annotations", "skupper.io/config-digest")
		assert.NilError(t, err)
		newDigest, _, err := unstructured.NestedString(after.Object, "spec", "template", "metadata", "annotations", "skupper.io/config-digest")
		assert.NilError(t, err)
		assert.Assert(t, oldDigest != newDigest)
	}
}

func TestAccessTokenRedemptionDoesNotMutateObservation(t *testing.T) {
	clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{
		f.site("site", "test", "none", false, false),
		&api.AccessToken{ObjectMeta: metav1.ObjectMeta{Name: "token", Namespace: "test"}},
	}, "")
	assert.NilError(t, err)
	h := newSiteScopeTest(t, clients)
	assert.NilError(t, h.run())
	tokens, err := h.scope.Caches.Tokens.ListNamespace("test")
	assert.NilError(t, err)
	before := tokens[0].DeepCopy()
	processor := watchers.NewEventProcessor("test", clients)
	t.Cleanup(processor.Stop)
	c := &Controller{siteScope: h.scope, eventProcessor: processor}
	clients.Skupper.(*skupperfake.Clientset).PrependReactor("update", "accesstokens", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("status unavailable")
	})
	assert.Assert(t, c.checkAccessToken("test/token", tokens[0]) != nil)
	assert.DeepEqual(t, tokens[0], before)
}

func TestObserveSiteIndependentOfEndpointReadiness(t *testing.T) {
	ctx := context.Background()
	clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{f.site("incumbent", "test", "none", false, false)}, "")
	assert.NilError(t, err)
	h := newSiteScopeTest(t, clients)
	assert.NilError(t, h.run())
	_, err = clients.Skupper.SkupperV2alpha1().Sites("test").Create(ctx, f.site("a-new-site", "test", "none", false, false), metav1.CreateOptions{})
	assert.NilError(t, err)
	c := &Controller{}
	h.scope.Caches.Pods = c.snapshotPods
	assert.Assert(t, errors.Is(h.run(), watchers.ErrObservationPending), "reconciliation still requires complete Pod observations")
	observed, err := h.scope.ObserveSite("test")
	assert.NilError(t, err)
	assert.Equal(t, observed.Name, "incumbent")
	h.scope.Caches.Tokens, h.scope.Caches.Secrets, h.scope.Caches.Connectors = nil, nil, nil
	observed, err = h.scope.ObserveSite("test")
	assert.NilError(t, err)
	assert.Equal(t, observed.Name, "incumbent")
	assert.NilError(t, clients.Skupper.SkupperV2alpha1().Sites("test").Delete(ctx, "incumbent", metav1.DeleteOptions{}))
	for _, observe := range h.observe {
		observe()
	}
	_, err = h.scope.ObserveSite("test")
	assert.Assert(t, err != nil, "surviving outputs must not select a replacement Site")
	h.scope.Caches.Sites = nil
	_, err = h.scope.ObserveSite("test")
	assert.Assert(t, err != nil, "identity inventories remain required")
}

func TestSiteScopeLegacyListenerClaims(t *testing.T) {
	for _, multiFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("multikey incumbent=%t", multiFirst), func(t *testing.T) {
			ctx := context.Background()
			definition := f.site("site", "test", "none", false, false)
			ordinary := f.listener("multiaddress-shared", "test", "shared", 8080)
			multi := f.multiKeyListener("shared", "test", "shared", 8080)
			endpoint, claim := "listener/multiaddress-shared", "Listener multiaddress-shared"
			if multiFirst {
				endpoint, claim = "multiAddress/shared", "MultiKeyListener shared"
			}
			config := qdr.InitialConfig("existing", string(definition.UID), "old", false, 3)
			config.Bridges.TcpListeners[endpoint] = qdr.TcpEndpoint{Name: endpoint, Port: "2400"}
			cm := siteScopeConfigMap(t, definition, "skupper-router", &config)
			service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "test", OwnerReferences: cm.OwnerReferences}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: "multiaddress-shared", Port: 8080, Protocol: corev1.ProtocolTCP}}}}
			service.Spec.Ports[0].TargetPort.IntVal = 2400
			clients, err := fakeclient.NewFakeClient("test", []runtime.Object{cm, service}, []runtime.Object{definition, ordinary, multi}, "")
			assert.NilError(t, err)
			h := newSiteScopeTest(t, clients)
			for _, phase := range []string{"backfill", "Service only", "drift"} {
				if phase == "Service only" {
					assert.NilError(t, clients.Kube.CoreV1().ConfigMaps("test").Delete(ctx, "skupper-router", metav1.DeleteOptions{}))
				}
				if phase == "drift" {
					observed, err := clients.Kube.CoreV1().Services("test").Get(ctx, "shared", metav1.GetOptions{})
					assert.NilError(t, err)
					observed.Spec.Ports[0].Name, observed.Spec.Ports[0].Port = "drifted", 8099
					_, err = clients.Kube.CoreV1().Services("test").Update(ctx, observed, metav1.UpdateOptions{})
					assert.NilError(t, err)
				}
				h.restart()
				assert.NilError(t, h.run())
				actual, err := clients.Kube.CoreV1().Services("test").Get(ctx, "shared", metav1.GetOptions{})
				assert.NilError(t, err)
				assert.Equal(t, actual.Annotations["internal.skupper.io/listener-claim-8080"], claim, phase)
				assert.Assert(t, h.config("skupper-router").Bridges.TcpListeners[endpoint].Port != "", phase)
				listener, err := clients.Skupper.SkupperV2alpha1().Listeners("test").Get(ctx, ordinary.Name, metav1.GetOptions{})
				assert.NilError(t, err)
				assert.Equal(t, listener.IsConfigured(), !multiFirst)
			}
		})
	}
}

func TestSiteScopeSecondaryOwnership(t *testing.T) {
	for _, ha := range []bool{false, true} {
		for _, owned := range []bool{false, true} {
			for _, marked := range []bool{false, true} {
				t.Run(fmt.Sprintf("ha=%t/owned=%t/marked=%t", ha, owned, marked), func(t *testing.T) {
					ctx := context.Background()
					definition := f.site("site", "test", "none", ha, false)
					config := qdr.InitialConfig("secondary", string(definition.UID), "old", false, 3)
					config.Bridges.TcpListeners["listener/listen"] = qdr.TcpEndpoint{Name: "listener/listen", Port: "2409"}
					cm := siteScopeConfigMap(t, definition, "skupper-router-2", &config)
					if !owned {
						cm.OwnerReferences = nil
						cm.Data = map[string]string{"unrelated": "preserve"}
					}
					if !marked {
						cm.Labels = nil
					}
					clients, err := fakeclient.NewFakeClient("test", []runtime.Object{cm}, []runtime.Object{definition, f.listener("listen", "test", "application", 8080)}, "")
					assert.NilError(t, err)
					h := newSiteScopeTest(t, clients)
					if ha && !owned {
						assert.ErrorContains(t, h.run(), "conflicting ownership")
						return
					}
					assert.NilError(t, h.run())
					if owned {
						assert.Equal(t, h.config("skupper-router").Bridges.TcpListeners["listener/listen"].Port, "2409")
					}
					actual, err := clients.Kube.CoreV1().ConfigMaps("test").Get(ctx, cm.Name, metav1.GetOptions{})
					if owned && marked && !ha {
						assert.Assert(t, apierrors.IsNotFound(err))
						return
					}
					assert.NilError(t, err)
					if !owned {
						assert.DeepEqual(t, actual.Data, cm.Data)
						assert.DeepEqual(t, actual.OwnerReferences, cm.OwnerReferences)
					}
				})
			}
		}
	}
}

func TestSiteScopePerTargetClaims(t *testing.T) {
	for _, multiFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("multikey incumbent=%t", multiFirst), func(t *testing.T) {
			ctx := context.Background()
			definition := f.site("site", "test", "none", false, false)
			definition.Status.Network = []api.SiteRecord{{Services: []api.ServiceRecord{{RoutingKey: "route.shared", Connectors: []string{"remote"}}, {RoutingKey: "route.other", Connectors: []string{"remote"}}}}}
			ordinary := f.listener("ordinary", "test", "base", 8080)
			ordinary.Spec.RoutingKey, ordinary.Spec.ExposePodsByName = "route", true
			portName := "ordinary"
			if multiFirst {
				portName = "multiaddress-multi"
			}
			service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "shared", Namespace: "test", OwnerReferences: []metav1.OwnerReference{{APIVersion: api.SchemeGroupVersion.String(), Kind: "Site", Name: definition.Name, UID: definition.UID}}}, Spec: corev1.ServiceSpec{Ports: []corev1.ServicePort{{Name: portName, Port: 8080, Protocol: corev1.ProtocolTCP}}}}
			clients, err := fakeclient.NewFakeClient("test", []runtime.Object{service}, []runtime.Object{definition, ordinary, f.multiKeyListener("multi", "test", "shared", 8080)}, "")
			assert.NilError(t, err)
			h := newSiteScopeTest(t, clients)
			assert.NilError(t, h.run())
			actual, err := clients.Kube.CoreV1().Services("test").Get(ctx, "shared", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Equal(t, actual.Spec.Ports[0].Name, portName)
			for _, name := range []string{"base", "other"} {
				_, err := clients.Kube.CoreV1().Services("test").Get(ctx, name, metav1.GetOptions{})
				assert.NilError(t, err)
			}
			current, err := clients.Skupper.SkupperV2alpha1().Sites("test").Get(ctx, "site", metav1.GetOptions{})
			assert.NilError(t, err)
			current.Status.Network = nil
			_, err = clients.Skupper.SkupperV2alpha1().Sites("test").UpdateStatus(ctx, current, metav1.UpdateOptions{})
			assert.NilError(t, err)
			assert.NilError(t, h.run())
			actual, err = clients.Kube.CoreV1().Services("test").Get(ctx, "shared", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Equal(t, actual.Spec.Ports[0].Name, "multiaddress-multi")
		})
	}
}

func TestSiteScopeReservedService(t *testing.T) {
	for _, host := range []string{"", "skupper-router-local", "application"} {
		t.Run("host="+host, func(t *testing.T) {
			ctx := context.Background()
			clients, err := fakeclient.NewFakeClient("test", nil, []runtime.Object{f.site("site", "test", "none", false, false), f.listener("listener", "test", host, 80)}, "")
			assert.NilError(t, err)
			h := newSiteScopeTest(t, clients)
			assert.NilError(t, h.run())
			current, err := clients.Skupper.SkupperV2alpha1().Listeners("test").Get(ctx, "listener", metav1.GetOptions{})
			assert.NilError(t, err)
			assert.Equal(t, current.IsConfigured(), host == "application")
			assert.Equal(t, len(h.config("skupper-router").Bridges.TcpListeners), map[bool]int{true: 1, false: 0}[host == "application"])
		})
	}
}
