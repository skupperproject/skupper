package controller

import (
	"fmt"
	"sync"

	"github.com/skupperproject/skupper/internal/kube/site"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
)

type podObservation struct {
	watcher *watchers.PodWatcher
	stop    chan struct{}
}

type podObservations struct {
	controller *Controller
	mu         sync.Mutex
	watches    map[site.PodSubscription]*podObservation
}

func (p *podObservations) Kind() string                                  { return "PodObservations" }
func (p *podObservations) Describe(event watchers.ResourceChange) string { return p.Kind() }
func (p *podObservations) Handle(event watchers.ResourceChange) error {
	return p.controller.reconcilePodWatches()
}

func (c *Controller) reconcilePodWatches() error {
	s := c.siteCaches
	for _, ready := range []func() bool{s.Sites.HasSynced(), s.Connectors.HasSynced(), s.Attached.HasSynced(), s.Bindings.HasSynced()} {
		if !ready() {
			return fmt.Errorf("%w: Pod subscription definitions not synchronized", watchers.ErrObservationPending)
		}
	}
	desired := map[site.PodSubscription]bool{}
	namespaces := map[string]bool{}
	for _, definition := range s.Sites.List() {
		if definition.DeletionTimestamp == nil && c.namespaces.observedIsControlled(definition.Namespace) {
			namespaces[definition.Namespace] = true
		}
	}
	attachments := map[string][]*skupperv2alpha1.AttachedConnector{}
	sourcesControlled := map[string]bool{}
	for _, attached := range s.Attached.List() {
		attachments[attached.Spec.SiteNamespace] = append(attachments[attached.Spec.SiteNamespace], attached)
		if _, checked := sourcesControlled[attached.Namespace]; !checked {
			sourcesControlled[attached.Namespace] = c.namespaces.observedIsControlled(attached.Namespace)
		}
	}
	for namespace := range namespaces {
		definitions, err := s.Sites.ListNamespace(namespace)
		if err != nil {
			return err
		}
		connectors, err := s.Connectors.ListNamespace(namespace)
		if err != nil {
			return err
		}
		bindings, err := s.Bindings.ListNamespace(namespace)
		if err != nil {
			return err
		}
		snapshot := site.Snapshot{Namespace: namespace, Sites: definitions, Connectors: connectors, Bindings: bindings,
			Attached: attachments[namespace], SnapshotParameters: site.SnapshotParameters{Controlled: true, SourcesControlled: sourcesControlled}}
		for _, query := range site.PodSubscriptions(snapshot) {
			desired[query] = true
		}
	}
	c.pods.mu.Lock()
	defer c.pods.mu.Unlock()
	select {
	case <-c.stopCh:
		return fmt.Errorf("Pod observation lifetime ended")
	default:
	}
	for query := range desired {
		if c.pods.watches[query] != nil {
			continue
		}
		observation := &podObservation{stop: make(chan struct{})}
		observation.watcher = c.eventProcessor.NewPodWatcher(query.Selector, query.Namespace, func(key string, _ *corev1.Pod) error {
			c.pods.mu.Lock()
			current := c.pods.watches[query] == observation
			c.pods.mu.Unlock()
			if current {
				return c.podNamespaceChanged(query.Namespace)
			}
			return nil
		}, projectSitePod)
		c.pods.watches[query] = observation
		observation.watcher.Start(observation.stop)
		go func() {
			if observation.watcher.Sync(observation.stop) {
				// Empty initial lists produce no Pod callback; sync itself must wake.
				c.eventProcessor.Enqueue(observation.watcher, query.Namespace)
			}
		}()
		c.log.Debug("Started Pod observation", "namespace", query.Namespace, "selector", query.Selector)
	}
	for query, observation := range c.pods.watches {
		if !desired[query] {
			close(observation.stop)
			delete(c.pods.watches, query)
			c.log.Debug("Retired Pod observation", "namespace", query.Namespace, "selector", query.Selector)
		}
	}
	return nil
}

func (c *Controller) syncInitialPods() bool {
	c.pods.mu.Lock()
	var initial []*watchers.PodWatcher
	for _, observation := range c.pods.watches {
		initial = append(initial, observation.watcher)
	}
	c.pods.mu.Unlock()
	for _, watcher := range initial {
		if !watcher.Sync(c.stopCh) {
			return false
		}
	}
	return true
}

func (c *Controller) stopPodWatches() {
	c.pods.mu.Lock()
	defer c.pods.mu.Unlock()
	for query, observation := range c.pods.watches {
		close(observation.stop)
		delete(c.pods.watches, query)
	}
}

func (c *Controller) podNamespaceChanged(namespace string) error {
	c.enqueueSite(namespace)
	attached, err := c.siteCaches.Attached.ListNamespace(namespace)
	if err != nil {
		return err
	}
	for _, definition := range attached {
		c.enqueueSite(definition.Spec.SiteNamespace)
	}
	return nil
}

// snapshotPods validates demand against the exact detached definitions being
// realized, so a newer selector cannot be mistaken for a synchronized empty set.
func (c *Controller) snapshotPods(s site.Snapshot) (map[site.PodSubscription][]*corev1.Pod, error) {
	c.pods.mu.Lock()
	defer c.pods.mu.Unlock()
	result := map[site.PodSubscription][]*corev1.Pod{}
	queries := site.PodSubscriptions(s)
	for _, query := range queries {
		observation := c.pods.watches[query]
		if observation != nil && observation.watcher.IsStopped() {
			return nil, fmt.Errorf("Pod observation stopped: %s selector %q", query.Namespace, query.Selector)
		}
	}
	for _, query := range queries {
		observation := c.pods.watches[query]
		if observation == nil || !observation.watcher.HasSynced()() {
			return nil, fmt.Errorf("%w: Pod observation not synchronized: %s selector %q", watchers.ErrObservationPending, query.Namespace, query.Selector)
		}
		result[query] = observation.watcher.List()
	}
	return result, nil
}

func projectSitePod(object interface{}) (interface{}, error) {
	pod := object.(*corev1.Pod)
	pod.Spec = corev1.PodSpec{}
	pod.ManagedFields = nil
	pod.Annotations = nil
	pod.OwnerReferences = nil
	pod.Finalizers = nil
	pod.Status = corev1.PodStatus{Phase: pod.Status.Phase, PodIP: pod.Status.PodIP, Conditions: pod.Status.Conditions}
	return pod, nil
}
