package site

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/skupperproject/skupper/internal/kube/site/resources"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
)

type siteActionResult struct {
	kind, namespace, name, action string
	outcome                       string
	duration                      time.Duration
	status                        *skupperv2alpha1.Status
	healthChanged                 bool
	err                           error
}

// Check lifetime and namespace control before each write.
func (m *Scope) allowWrite(namespace string) error {
	if m.Stop == nil {
		return fmt.Errorf("Site scope lifetime unavailable")
	}
	select {
	case <-m.Stop:
		return fmt.Errorf("Site scope retired")
	default:
	}
	if m.Controlled == nil || !m.Controlled(namespace) {
		return fmt.Errorf("Site scope namespace is not controlled")
	}
	return nil
}

func observedIdentity(object metav1.Object) error {
	if object.GetUID() == "" || object.GetResourceVersion() == "" {
		return fmt.Errorf("guarded Site operation requires observed UID and resourceVersion")
	}
	return nil
}

// execute persists TLS revisions before publishing configs and rolling Deployments.
func (m *Scope) execute(ctx context.Context, p sitePlan) (results []siteActionResult, err error) {
	e := siteExecution{scope: m, ctx: ctx, plan: p, results: append([]siteActionResult(nil), p.failures...), blocked: map[string]error{}}
	defer func() {
		cleanupResults, cleanupErr := m.cleanup(ctx, p)
		results = append(results, cleanupResults...)
		err = errors.Join(err, cleanupErr)
	}()
	if err := e.recreateIncompatibleResources(); err != nil {
		return e.results, err
	}
	e.applyTLSSecrets()
	e.applyCertificates()
	defaultAccessUID := e.applyRouterAccess()
	e.applySecuredAccess(defaultAccessUID)
	e.blockFailedPrerequisites()
	e.applyNativeResources()
	e.publishRouterConfigs()
	e.applyDeployments()
	return e.results, resultErrors(e.results)
}

// siteExecution tracks outcomes and publication dependencies for one pass only.
type siteExecution struct {
	scope   *Scope
	ctx     context.Context
	plan    sitePlan
	results []siteActionResult
	blocked map[string]error
}

func (e *siteExecution) run(kind, action string, object metav1.Object, operation func() error) error {
	result := e.scope.executeAction(kind, action, object, operation)
	e.results = append(e.results, result)
	return result.err
}

func (e *siteExecution) recreateIncompatibleResources() error {
	m, ctx, p := e.scope, e.ctx, e.plan
	for _, object := range p.recreateNative {
		if err := e.run(object.GetKind(), "delete", object, func() error {
			if err := observedIdentity(object); err != nil {
				return err
			}
			uid, rv := object.GetUID(), object.GetResourceVersion()
			background := metav1.DeletePropagationBackground
			err := m.Clients.GetDynamicClient().Resource(nativeResource(object)).Namespace(object.GetNamespace()).Delete(ctx, object.GetName(), metav1.DeleteOptions{
				Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}, PropagationPolicy: &background,
			})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}); err != nil {
			return err
		}
	}
	if p.requiresRecreation() {
		return fmt.Errorf("router Deployment selector migration awaiting fresh observation")
	}
	return nil
}

func (e *siteExecution) applyTLSSecrets() {
	m, ctx, p := e.scope, e.ctx, e.plan
	for _, secret := range p.tlsSecrets {
		e.run("Secret", "update", secret, func() error {
			if err := observedIdentity(secret); err != nil {
				return err
			}
			_, err := m.Clients.GetKubeClient().CoreV1().Secrets(secret.Namespace).Update(ctx, secret.DeepCopy(), metav1.UpdateOptions{})
			return err
		})
	}
}

func (e *siteExecution) applyCertificates() {
	m, ctx, p := e.scope, e.ctx, e.plan
	for _, certificate := range p.certificates {
		action := "create"
		if certificate.UID != "" {
			action = "update"
		}
		e.run("Certificate", action, certificate, func() error {
			client := m.Clients.GetSkupperClient().SkupperV2alpha1().Certificates(certificate.Namespace)
			if action == "create" {
				_, err := client.Create(ctx, certificate, metav1.CreateOptions{})
				return err
			}
			if err := observedIdentity(certificate); err != nil {
				return err
			}
			_, err := client.Update(ctx, certificate, metav1.UpdateOptions{})
			return err
		})
	}
}

func (e *siteExecution) applyRouterAccess() types.UID {
	m, ctx, p := e.scope, e.ctx, e.plan
	var defaultAccessUID types.UID
	if access := p.routerAccess; access != nil {
		action := "create"
		if access.UID != "" {
			action = "update"
		}
		e.run("RouterAccess", action, access, func() error {
			client := m.Clients.GetSkupperClient().SkupperV2alpha1().RouterAccesses(access.Namespace)
			var written *skupperv2alpha1.RouterAccess
			var err error
			if action == "create" {
				written, err = client.Create(ctx, access.DeepCopy(), metav1.CreateOptions{})
			} else if err = observedIdentity(access); err == nil {
				written, err = client.Update(ctx, access.DeepCopy(), metav1.UpdateOptions{})
			}
			if err == nil {
				defaultAccessUID = written.UID
			}
			return err
		})
	}
	return defaultAccessUID
}

func (e *siteExecution) applySecuredAccess(defaultAccessUID types.UID) {
	m, ctx, p := e.scope, e.ctx, e.plan
	for _, intent := range p.accesses {
		access := intent.DeepCopy()
		if defaultAccessUID != "" && p.desired.DefaultAccess != nil {
			for i, ref := range access.OwnerReferences {
				if ref.Kind == "RouterAccess" && ref.Name == p.desired.DefaultAccess.Name && ref.UID == "" {
					access.OwnerReferences[i].UID = defaultAccessUID
				}
			}
		}
		if len(access.OwnerReferences) == 1 && access.OwnerReferences[0].UID == "" {
			continue
		}
		action := "create"
		if access.UID != "" {
			action = "update"
		}
		e.run("SecuredAccess", action, access, func() error {
			client := m.Clients.GetSkupperClient().SkupperV2alpha1().SecuredAccesses(access.Namespace)
			if action == "create" {
				_, err := client.Create(ctx, access, metav1.CreateOptions{})
				return err
			}
			if err := observedIdentity(access); err != nil {
				return err
			}
			_, err := client.Update(ctx, access, metav1.UpdateOptions{})
			return err
		})
	}
}

func (e *siteExecution) applyNative(operation nativeOperation) error {
	m, ctx := e.scope, e.ctx
	object := operation.desired
	if operation.err != nil {
		return e.run(object.GetKind(), "plan", object, func() error { return operation.err })
	}
	if !operation.required {
		e.results = append(e.results, siteActionResult{kind: object.GetKind(), namespace: object.GetNamespace(), name: object.GetName(), action: "update", outcome: "unchanged"})
		return nil
	}
	if len(operation.handoff) != 0 {
		if err := e.run(object.GetKind(), "update", object, func() error {
			written, err := m.Clients.GetDynamicClient().Resource(nativeResource(object)).Namespace(object.GetNamespace()).Patch(ctx, object.GetName(), types.JSONPatchType, operation.handoff, metav1.PatchOptions{})
			if err == nil {
				operation.observed = written
			}
			return err
		}); err != nil {
			return err
		}
	}
	action := "create"
	if operation.observed != nil {
		action = "update"
	}
	unchanged := false
	if err := e.run(object.GetKind(), action, object, func() error {
		written, err := resources.ApplyNative(ctx, m.Clients.GetDynamicClient().Resource(nativeResource(object)).Namespace(object.GetNamespace()), operation.observed, object, "skupper-controller")
		if err == nil {
			err = m.applyCache.Remember(written, object)
		}
		unchanged = err == nil && operation.observed != nil && written.GetResourceVersion() == operation.observed.GetResourceVersion()
		return err
	}); err != nil {
		return err
	}
	if unchanged {
		e.results[len(e.results)-1].outcome = "unchanged"
	}
	return nil
}

func (e *siteExecution) blockFailedPrerequisites() {
	p, blocked := e.plan, e.blocked
	// Durable TLS associations and Certificate definitions precede every
	// configuration that can refer to them. Native outputs may still progress.
	for _, result := range e.results {
		if result.err != nil && result.kind == "ConfigMap" {
			blocked[result.name] = result.err
		}
		if result.err != nil && (result.kind == "Secret" || result.kind == "Certificate") {
			for _, group := range p.desired.Groups {
				blocked[group] = errors.Join(blocked[group], result.err)
			}
		}
	}
}

func (e *siteExecution) applyNativeResources() {
	p, blocked := e.plan, e.blocked
	for _, operation := range p.native {
		if operation.desired.GetKind() != "Deployment" {
			e.applyNative(operation)
		} else if operation.err != nil {
			blocked[operation.desired.GetName()] = operation.err
		}
	}
}

func (e *siteExecution) publishRouterConfigs() {
	m, ctx, p, blocked := e.scope, e.ctx, e.plan, e.blocked
	for _, group := range p.desired.Groups {
		if failure := blocked[group]; failure != nil {
			e.results = append(e.results, siteActionResult{kind: "ConfigMap", namespace: p.desired.Site.Namespace, name: group, action: "blocked", outcome: "failed", err: failure})
		}
	}
	for _, cm := range p.configMaps {
		if blocked[cm.Name] != nil {
			continue
		}
		action := "create"
		if cm.UID != "" {
			action = "update"
		}
		if failure := e.run("ConfigMap", action, cm, func() error {
			client := m.Clients.GetKubeClient().CoreV1().ConfigMaps(cm.Namespace)
			if action == "create" {
				_, err := client.Create(ctx, cm.DeepCopy(), metav1.CreateOptions{})
				return err
			}
			if err := observedIdentity(cm); err != nil {
				return err
			}
			_, err := client.Update(ctx, cm.DeepCopy(), metav1.UpdateOptions{})
			return err
		}); failure != nil {
			blocked[cm.Name] = failure
		}
	}
}

func (e *siteExecution) applyDeployments() {
	p, blocked := e.plan, e.blocked
	// Publish configuration before changing the digest that rolls its router.
	// A failed publication must leave the old Deployment intact for retry.
	for _, operation := range p.native {
		if operation.desired.GetKind() != "Deployment" {
			continue
		}
		if failure := blocked[operation.desired.GetName()]; failure != nil {
			e.results = append(e.results, siteActionResult{kind: "Deployment", namespace: operation.desired.GetNamespace(), name: operation.desired.GetName(), action: "blocked", outcome: "failed", err: failure})
			continue
		}
		e.applyNative(operation)
	}
}

func resultErrors(results []siteActionResult) error {
	var err error
	for _, result := range results {
		err = errors.Join(err, result.err)
	}
	return err
}

func (m *Scope) executeAction(kind, action string, object metav1.Object, operation func() error) siteActionResult {
	started := time.Now()
	result := siteActionResult{kind: kind, action: action, namespace: object.GetNamespace(), name: object.GetName(), outcome: "succeeded"}
	result.err = m.allowWrite(result.namespace)
	if result.err == nil {
		result.err = operation()
	}
	if result.err != nil {
		result.outcome = "failed"
	}
	result.duration = time.Since(started)
	return result
}

// Cleanup attempts each deletion even when other operations fail.
func (m *Scope) cleanup(ctx context.Context, p sitePlan) ([]siteActionResult, error) {
	var results []siteActionResult
	var cleanupErr error
	remove := func(kind string, object metav1.Object, operation func(metav1.DeleteOptions) error) {
		missing := false
		result := m.executeAction(kind, "delete", object, func() error {
			if err := observedIdentity(object); err != nil {
				return err
			}
			uid, rv := object.GetUID(), object.GetResourceVersion()
			err := operation(metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &rv}})
			if apierrors.IsNotFound(err) {
				missing = true
				return nil
			}
			return err
		})
		if missing {
			result.outcome = "unchanged"
		}
		results = append(results, result)
		cleanupErr = errors.Join(cleanupErr, result.err)
	}
	for _, object := range p.deleteNative {
		remove(object.GetKind(), object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetDynamicClient().Resource(nativeResource(object)).Namespace(object.GetNamespace()).Delete(ctx, object.GetName(), options)
		})
	}
	for _, object := range p.deleteServices {
		remove("Service", object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetKubeClient().CoreV1().Services(object.Namespace).Delete(ctx, object.Name, options)
		})
	}
	for _, object := range p.deleteConfigMaps {
		remove("ConfigMap", object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetKubeClient().CoreV1().ConfigMaps(object.Namespace).Delete(ctx, object.Name, options)
		})
	}
	for _, object := range p.deleteAccesses {
		remove("SecuredAccess", object, func(options metav1.DeleteOptions) error {
			return m.Clients.GetSkupperClient().SkupperV2alpha1().SecuredAccesses(object.Namespace).Delete(ctx, object.Name, options)
		})
	}
	return results, cleanupErr
}
