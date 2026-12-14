package site

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/skupperproject/skupper/internal/network"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

type siteStatusUpdate struct {
	kind          string
	before, after runtime.Object
}

func (m *Scope) updateStatuses(ctx context.Context, s Snapshot, d Desired, derivationErr error, derivationComplete bool, actions []siteActionResult) ([]siteActionResult, error) {
	updates := m.deriveStatuses(s, d, derivationErr, derivationComplete, actions)
	var results []siteActionResult
	var statusErr error
	for _, update := range updates {
		result := m.persistStatus(ctx, s.Namespace, update)
		results = append(results, result)
		statusErr = errors.Join(statusErr, result.err)
	}
	return results, statusErr
}

// Condition timestamps reflect the completed execution pass.
func (m *Scope) deriveStatuses(s Snapshot, d Desired, derivationErr error, derivationComplete bool, actions []siteActionResult) []siteStatusUpdate {
	aggregateErr := errors.Join(derivationErr, resultErrors(actions))
	outputErrors, publicationErr := collectOutputFailures(actions)
	configurationErr := firstError(derivationErr, publicationErr)
	portErrors := map[string]error{}
	for _, host := range slices.Sorted(maps.Keys(d.Exposures)) {
		if err := outputErrors["Service/"+host]; err != nil {
			for name := range d.Exposures[host].Ports {
				portErrors[name] = errors.Join(portErrors[name], err)
			}
		}
	}
	var updates []siteStatusUpdate
	record := func(kind string, before, after runtime.Object) {
		updates = append(updates, siteStatusUpdate{kind: kind, before: before, after: after})
	}
	counts := &BindingStatus{connectors: map[string][]string{}, listeners: map[string][]string{}}
	counts.populate(d.Network)
	matchingPending := ""
	if derivationComplete {
		if !slices.ContainsFunc(d.RouterPods, func(p *corev1.Pod) bool { return p.DeletionTimestamp == nil && isPodRunning(p) && isPodReady(p) }) {
			matchingPending = "Router is not running"
		} else if d.NetworkError != nil {
			matchingPending = "Network status unavailable"
		}
	}
	for _, observed := range s.Listeners {
		object := observed.DeepCopy()
		object.SetConfigured(firstError(d.Listeners[object.Name].Err, portErrors[object.Name], configurationErr))
		if derivationComplete {
			object.SetHasMatchingConnector(matchingPending == "" && len(counts.connectors[object.Spec.RoutingKey]) != 0)
		}
		if matchingPending != "" {
			setMatchingPending(&object.Status.Status, object.Generation, matchingPending)
		}
		record("Listener", observed, object)
	}
	for _, observed := range s.Connectors {
		object := observed.DeepCopy()
		condition := d.Connectors[object.Name]
		object.SetConfigured(firstError(condition.Err, configurationErr))
		if derivationComplete {
			object.SetHasMatchingListener(matchingPending == "" && len(counts.listeners[object.Spec.RoutingKey]) != 0)
		}
		if matchingPending != "" {
			setMatchingPending(&object.Status.Status, object.Generation, matchingPending)
		}
		record("Connector", observed, object)
	}
	for _, observed := range s.MultiKeyListeners {
		object := observed.DeepCopy()
		object.SetConfigured(firstError(d.MultiKeyListeners[object.Name].Err, portErrors[multiKeyListenerPortName(object.Name)], configurationErr))
		var reachable []string
		for _, key := range object.GetRoutingKeys() {
			if matchingPending == "" && len(counts.connectors[key]) != 0 {
				reachable = append(reachable, key)
			}
		}
		if derivationComplete {
			object.SetHasDestination(len(reachable) != 0)
			object.SetRoutingKeysReachable(reachable)
		}
		if matchingPending != "" {
			state := skupperv2alpha1.PendingCondition(matchingPending)
			object.Status.SetCondition(skupperv2alpha1.CONDITION_TYPE_OPERATIONAL, state, object.Generation)
			if !meta.IsStatusConditionFalse(object.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED) {
				object.Status.StatusType, object.Status.Message = state.Reason, state.Message
			}
		}
		ready := skupperv2alpha1.ConditionState{Status: metav1.ConditionFalse, Reason: object.Status.StatusType, Message: object.Status.Message}
		if object.Status.StatusType == skupperv2alpha1.StatusReady {
			ready.Status = metav1.ConditionTrue
		}
		object.Status.SetCondition(skupperv2alpha1.CONDITION_TYPE_READY, ready, object.Generation)
		record("MultiKeyListener", observed, object)
	}
	for _, observed := range s.Attached {
		if observed.Spec.SiteNamespace != s.Namespace || !s.SourcesControlled[observed.Namespace] {
			continue
		}
		object := observed.DeepCopy()
		condition := d.Attached[object.Namespace+"/"+object.Name]
		if d.Site == nil && condition.Err == nil {
			condition.Err = fmt.Errorf("No active site in namespace")
		}
		object.SetConfigured(firstError(condition.Err, configurationErr))
		record("AttachedConnector", observed, object)
	}
	for _, observed := range s.Bindings {
		object := observed.DeepCopy()
		object.SetConfigured(firstError(d.Bindings[object.Name].Err, configurationErr))
		if derivationComplete {
			object.SetHasMatchingListener(matchingPending == "" && len(counts.listeners[object.Spec.RoutingKey]) != 0)
		}
		if matchingPending != "" {
			setMatchingPending(&object.Status.Status, object.Generation, matchingPending)
		}
		record("AttachedConnectorBinding", observed, object)
	}
	linkRecords := map[string]skupperv2alpha1.LinkRecord{}
	if derivationComplete && d.Site != nil {
		for _, link := range network.GetLinkRecordsForSite(d.Site.GetSiteId(), d.Network) {
			linkRecords[link.Name] = link
		}
	}
	for _, observed := range s.Links {
		object := observed.DeepCopy()
		object.SetConfigured(firstError(d.Links[object.Name].Err, configurationErr))
		if link, ok := linkRecords[object.Name]; ok {
			object.SetOperational(link.Operational, link.RemoteSiteId, link.RemoteSiteName)
		}
		record("Link", observed, object)
	}
	accessUpdates, endpoints := deriveRouterAccessStatuses(s, d, configurationErr, derivationComplete, outputErrors)
	updates = append(updates, accessUpdates...)
	updates = append(updates, m.deriveSiteStatuses(s, d, aggregateErr, derivationComplete, endpoints)...)
	if derivationComplete && d.Site == nil {
		for _, observed := range s.Tokens {
			if !observed.IsRedeemed() {
				continue
			}
			object := observed.DeepCopy()
			object.SetRedeemedWithSiteDeletion()
			record("AccessToken", observed, object)
		}
	}
	return updates
}

func collectOutputFailures(actions []siteActionResult) (map[string]error, error) {
	outputErrors := map[string]error{}
	var publicationErr error
	for _, action := range actions {
		if action.err == nil {
			continue
		}
		key := action.kind + "/" + action.name
		outputErrors[key] = errors.Join(outputErrors[key], action.err)
		if action.action != "delete" && action.kind == "ConfigMap" {
			publicationErr = firstError(publicationErr, action.err)
		}
	}
	return outputErrors, publicationErr
}

func deriveRouterAccessStatuses(s Snapshot, d Desired, configurationErr error, derivationComplete bool, outputErrors map[string]error) ([]siteStatusUpdate, []skupperv2alpha1.Endpoint) {
	var updates []siteStatusUpdate
	var endpoints []skupperv2alpha1.Endpoint
	for _, observed := range s.RouterAccesses {
		object := observed.DeepCopy()
		tlsErr := s.tlsError(object.Spec.TlsCredentials)
		accessErr := d.RouterAccessErrors[object.Name]
		err := firstError(accessErr, tlsErr, outputErrors["RouterAccess/"+object.Name], outputErrors["SecuredAccess/"+object.Name], outputErrors["SecuredAccess/"+object.Name+"-2"], configurationErr)
		if derivationComplete && d.Site == nil {
			err = errors.Join(err, fmt.Errorf("No active site in namespace"))
		}
		if derivationComplete && accessErr != nil {
			for _, endpoint := range object.Status.Endpoints {
				object.Resolve(nil, endpoint.Group)
			}
		}
		object.SetConfigured(err)
		if derivationComplete {
			object.Status.Endpoints = slices.DeleteFunc(object.Status.Endpoints, func(endpoint skupperv2alpha1.Endpoint) bool {
				return !slices.Contains(d.Groups, endpoint.Group)
			})
		}
		for _, group := range d.Groups {
			if !derivationComplete {
				break
			}
			var resolved []skupperv2alpha1.Endpoint
			for _, access := range s.Accesses {
				name := object.Name
				if group != "skupper-router" {
					name += "-2"
				}
				if accessErr == nil && access.Name == name && reflect.DeepEqual(access.OwnerReferences, routerAccessOwner(object)) {
					resolved = append(resolved, access.Status.Endpoints...)
				}
			}
			object.Resolve(resolved, group)
		}
		if derivationComplete && len(d.Groups) == 0 {
			object.Resolve(nil, "")
		}
		slices.SortFunc(object.Status.Endpoints, compareEndpoint)
		endpoints = append(endpoints, object.Status.Endpoints...)
		updates = append(updates, siteStatusUpdate{kind: "RouterAccess", before: observed, after: object})
	}
	slices.SortFunc(endpoints, compareEndpoint)
	return updates, endpoints
}

func (m *Scope) deriveSiteStatuses(s Snapshot, d Desired, aggregateErr error, derivationComplete bool, endpoints []skupperv2alpha1.Endpoint) []siteStatusUpdate {
	var updates []siteStatusUpdate
	for _, observed := range s.Sites {
		if observed.DeletionTimestamp != nil {
			continue
		}
		object := observed.DeepCopy()
		object.Status.Controller = &m.Controller
		if d.Site == nil || object.UID != d.Site.UID {
			err := aggregateErr
			if d.Site != nil {
				err = errors.Join(err, fmt.Errorf("An active site already exists in the namespace (%s)", d.Site.Name))
			} else if err == nil {
				err = fmt.Errorf("No active site in namespace")
			}
			object.SetConfigured(err)
		} else if !derivationComplete {
			object.SetConfigured(aggregateErr)
		} else {
			object.Status.DefaultIssuer = object.DefaultIssuer()
			object.SetConfigured(errors.Join(aggregateErr, d.LinkAccessError))
			object.Status.Network = d.Network
			object.Status.SitesInNetwork = len(d.Network)
			object.SetEndpoints(endpoints)
			state := skupperv2alpha1.PendingCondition("No router pod is ready")
			pods := slices.Clone(d.RouterPods)
			slices.SortFunc(pods, func(a, b *corev1.Pod) int { return compareDefinition(a, b) })
			for _, pod := range pods {
				if pod.DeletionTimestamp != nil {
					continue
				}
				if isPodRunning(pod) && isPodReady(pod) {
					state = skupperv2alpha1.ReadyCondition()
					break
				}
				state = podState(pod)
			}
			// Preserve the initial "Not Running" aggregate until a Pod has
			// actually been observed. Once Running exists, an empty inventory
			// must withdraw prior readiness (including deletion of the last Pod).
			if len(pods) != 0 || meta.FindStatusCondition(object.Status.Conditions, skupperv2alpha1.CONDITION_TYPE_RUNNING) != nil {
				object.SetRunning(state)
			}
			object.RefreshAggregatedStatus()
		}
		updates = append(updates, siteStatusUpdate{kind: "Site", before: observed, after: object})
	}
	return updates
}

// Only successfully returned status observations enter action logs.
func (m *Scope) persistStatus(ctx context.Context, namespace string, update siteStatusUpdate) (result siteActionResult) {
	started := time.Now()
	result = siteActionResult{kind: update.kind, action: "status", outcome: "succeeded"}
	defer func() {
		result.duration = time.Since(started)
		if result.err != nil {
			result.outcome = "failed"
		}
	}()
	previous, previousHealth, err := siteStatus(update.before)
	if err != nil {
		result.err = err
		return
	}
	status, health, err := siteStatus(update.after)
	if err != nil {
		result.err = err
		return
	}
	current, err := meta.Accessor(update.after)
	if err != nil {
		result.err = err
		return
	}
	result.namespace, result.name = current.GetNamespace(), current.GetName()
	equal, err := siteStatusesEqual(previous, status)
	if err == nil && equal {
		result.outcome = "unchanged"
	} else if err == nil {
		err = m.allowWrite(namespace)
		if err == nil {
			err = m.allowWrite(current.GetNamespace())
		}
		if err == nil {
			err = observedIdentity(current)
		}
		if err == nil {
			var confirmed runtime.Object
			confirmed, err = m.writeStatus(ctx, update.after)
			if err == nil {
				_, health, err = siteStatus(confirmed)
			}
		}
	}
	result.err = err
	if err == nil {
		result.status = health
		result.healthChanged = previousHealth.StatusType != health.StatusType ||
			previousHealth.Message != health.Message || len(previousHealth.Conditions) != len(health.Conditions)
		for _, condition := range health.Conditions {
			before := meta.FindStatusCondition(previousHealth.Conditions, condition.Type)
			if before == nil || before.Status != condition.Status || before.Reason != condition.Reason || before.Message != condition.Message {
				result.healthChanged = true
				break
			}
		}
	}
	return
}

func firstError(failures ...error) error {
	for _, err := range failures {
		if err != nil {
			return err
		}
	}
	return nil
}

func setMatchingPending(status *skupperv2alpha1.Status, generation int64, message string) {
	state := skupperv2alpha1.PendingCondition(message)
	status.SetCondition(skupperv2alpha1.CONDITION_TYPE_MATCHED, state, generation)
	if configured := meta.FindStatusCondition(status.Conditions, skupperv2alpha1.CONDITION_TYPE_CONFIGURED); configured != nil && configured.Status == metav1.ConditionFalse {
		state = skupperv2alpha1.ConditionState{Status: configured.Status, Reason: skupperv2alpha1.StatusType(configured.Reason), Message: configured.Message}
	}
	status.SetCondition(skupperv2alpha1.CONDITION_TYPE_READY, state, generation)
	status.StatusType, status.Message = state.Reason, state.Message
}

// siteStatus returns full and aggregate status for read-only comparison.
func siteStatus(object runtime.Object) (any, *skupperv2alpha1.Status, error) {
	switch o := object.(type) {
	case *skupperv2alpha1.Site:
		return &o.Status, &o.Status.Status, nil
	case *skupperv2alpha1.Listener:
		return &o.Status, &o.Status.Status, nil
	case *skupperv2alpha1.MultiKeyListener:
		return &o.Status, &skupperv2alpha1.Status{Conditions: o.Status.Conditions, StatusType: o.Status.StatusType, Message: o.Status.Message}, nil
	case *skupperv2alpha1.Connector:
		return &o.Status, &o.Status.Status, nil
	case *skupperv2alpha1.AttachedConnector:
		return &o.Status, &o.Status.Status, nil
	case *skupperv2alpha1.AttachedConnectorBinding:
		return &o.Status, &o.Status.Status, nil
	case *skupperv2alpha1.Link:
		return &o.Status, &o.Status.Status, nil
	case *skupperv2alpha1.RouterAccess:
		return &o.Status, &o.Status.Status, nil
	case *skupperv2alpha1.AccessToken:
		return &o.Status, &o.Status.Status, nil
	default:
		return nil, nil, fmt.Errorf("unsupported Site status object %T", object)
	}
}

func siteStatusesEqual(before, after any) (bool, error) {
	if reflect.DeepEqual(before, after) {
		return true, nil
	}
	// Compare serialized status to account for omitted empty fields and time precision.
	previous, err := runtime.DefaultUnstructuredConverter.ToUnstructured(before)
	if err != nil {
		return false, err
	}
	current, err := runtime.DefaultUnstructuredConverter.ToUnstructured(after)
	if err != nil {
		return false, err
	}
	return reflect.DeepEqual(previous, current), nil
}

func compareEndpoint(a, b skupperv2alpha1.Endpoint) int {
	return slices.Compare([]string{a.Group, a.Name, a.Host, a.Port}, []string{b.Group, b.Name, b.Host, b.Port})
}

func (m *Scope) writeStatus(ctx context.Context, object runtime.Object) (runtime.Object, error) {
	client := m.Clients.GetSkupperClient().SkupperV2alpha1()
	options := metav1.UpdateOptions{}
	switch o := object.(type) {
	case *skupperv2alpha1.Site:
		return client.Sites(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.Listener:
		return client.Listeners(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.MultiKeyListener:
		return client.MultiKeyListeners(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.Connector:
		return client.Connectors(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.AttachedConnector:
		return client.AttachedConnectors(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.AttachedConnectorBinding:
		return client.AttachedConnectorBindings(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.Link:
		return client.Links(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.RouterAccess:
		return client.RouterAccesses(o.Namespace).UpdateStatus(ctx, o, options)
	case *skupperv2alpha1.AccessToken:
		return client.AccessTokens(o.Namespace).UpdateStatus(ctx, o, options)
	default:
		return nil, fmt.Errorf("unsupported Site status object %T", object)
	}
}
