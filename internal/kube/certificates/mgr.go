// Package certificates maintains a Secret for each Certificate scope.
package certificates

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/skupperproject/skupper/internal/kube/site/labels"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/cache"
)

type ControllerContext interface {
	IsControlled(namespace string) bool
	SnapshotMetadata(namespace string) *labels.LabelsAndAnnotations
}

type CertificateManagerImpl struct {
	certificateWatcher *watchers.CertificateWatcher
	secretWatcher      *watchers.SecretWatcher
	processor          *watchers.EventProcessor
	context            ControllerContext
	logger             *slog.Logger
	// tests inject a fake clock.
	now func() time.Time
}

func NewCertificateManager(processor *watchers.EventProcessor) *CertificateManagerImpl {
	return &CertificateManagerImpl{processor: processor, logger: slog.Default(), now: time.Now}
}

func (m *CertificateManagerImpl) SetControllerContext(context ControllerContext) { m.context = context }

func (m *CertificateManagerImpl) BindCaches(certificates *watchers.CertificateWatcher, secrets *watchers.SecretWatcher) {
	m.certificateWatcher = certificates
	m.secretWatcher = secrets
}

func (m *CertificateManagerImpl) isControlled(namespace string) bool {
	return m.context == nil || m.context.IsControlled(namespace)
}

func (m *CertificateManagerImpl) Kind() string { return "CertificateScope" }
func (m *CertificateManagerImpl) Describe(event watchers.ResourceChange) string {
	return m.Kind() + " " + event.Key
}

// Handle Certificate Scope
func (m *CertificateManagerImpl) Handle(event watchers.ResourceChange) (err error) {
	phase := "key"
	var results []certificateActionResult
	defer func() { m.logResults(event.Key, phase, results, err) }()
	namespace, _, err := cache.SplitMetaNamespaceKey(event.Key)
	if err != nil || !m.isControlled(namespace) {
		return err
	}
	phase = "snapshot"
	snapshot, err := m.snapshot(event.Key)
	if err != nil {
		return err
	}
	phase = "plan"
	plan := planCertificate(snapshot)
	phase = "execute"
	results, err = m.execute(plan)
	return err
}

func (m *CertificateManagerImpl) logResults(key, phase string, results []certificateActionResult, err error) {
	logger := m.logger.With("component", "kube.certificates.manager", "scope", "Certificate", "key", key)
	failedActions, unchangedActions := 0, 0
	for _, result := range results {
		level := slog.LevelInfo
		if result.outcome == actionUnchanged {
			level = slog.LevelDebug
			unchangedActions++
		} else if result.err != nil {
			level = slog.LevelError
			failedActions++
		}
		action := "update"
		if result.action == createSecret {
			action = "create"
		} else if result.action == reconcileStatus {
			action = "status"
		}
		attributes := []any{"action", action, "kind", result.resourceKind, "namespace", result.namespace, "name", result.name,
			"outcome", result.outcome, "duration", result.duration}
		if result.action == renewSecret {
			attributes = append(attributes, "operation", "renew")
		}
		if result.reason != "" {
			attributes = append(attributes, "reason", result.reason)
		}
		if result.err != nil {
			attributes = append(attributes, "error", result.err)
		}
		if result.action == reconcileStatus && result.err == nil {
			conditions := make([]map[string]any, 0, len(result.conditions))
			for _, c := range result.conditions {
				conditions = append(conditions, map[string]any{"type": c.Type, "status": c.Status,
					"reason": c.Reason, "message": c.Message, "observed_generation": c.ObservedGeneration})
			}
			attributes = append(attributes, "conditions", conditions)
		}
		logger.Log(context.Background(), level, result.logMessage(key), attributes...)
	}
	outcome := actionSucceeded
	if err != nil {
		outcome = actionFailed
	}
	attributes := []any{"phase", phase, "actions", len(results), "failed_actions", failedActions,
		"unchanged_actions", unchangedActions, "outcome", outcome}
	if err != nil && phase != "execute" {
		attributes = append(attributes, "error", err)
	}
	logger.Debug("Reconciled certificate scope", attributes...)
}

func (r certificateActionResult) logMessage(key string) string {
	target := r.namespace + "/" + r.name
	var operation, completed string
	switch r.action {
	case createSecret:
		operation, completed = "create Secret "+target+" for Certificate "+key, "Created Secret "+target+" for Certificate "+key
	case renewSecret, updateMetadata:
		operation, completed = "update Secret "+target+" for Certificate "+key, "Updated Secret "+target+" for Certificate "+key
	case cleanupCertificate:
		operation, completed = "update Certificate "+target+" owner contributions", "Updated Certificate "+target+" owner contributions"
	case reconcileStatus:
		operation, completed = "update Certificate "+target+" status", "Updated Certificate "+target+" status"
		if r.outcome == actionUnchanged {
			completed = "Certificate " + target + " status unchanged"
		}
		if r.err == nil && len(r.conditions) != 0 {
			var conditions []string
			for _, c := range r.conditions {
				conditions = append(conditions, fmt.Sprintf("%s=%s (%s)", c.Type, c.Status, c.Reason))
			}
			completed += ": " + strings.Join(conditions, ", ")
		}
	}
	if r.outcome == actionFailed {
		return "Failed to " + operation
	}
	return completed
}

func isSecretControlled(secret *corev1.Secret) bool {
	if _, ok := secret.Annotations[annotationKeySkupperControlled]; ok {
		return true
	}
	for _, owner := range secret.OwnerReferences {
		if owner.Kind == "Certificate" && owner.APIVersion == "skupper.io/v2alpha1" {
			return true
		}
	}
	return false
}

func ownerReferences(cert *skupperv2alpha1.Certificate) []metav1.OwnerReference {
	return []metav1.OwnerReference{{Kind: "Certificate", APIVersion: "skupper.io/v2alpha1", Name: cert.Name, UID: cert.UID}}
}
