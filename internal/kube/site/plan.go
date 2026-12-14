package site

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/skupperproject/skupper/internal/kube/certificates"
	kubeqdr "github.com/skupperproject/skupper/internal/kube/qdr"
	"github.com/skupperproject/skupper/internal/kube/resource"
	"github.com/skupperproject/skupper/internal/kube/site/resources"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

type nativeOperation struct {
	observed, desired *unstructured.Unstructured
	required          bool
	handoff           []byte
	err               error
}

type sitePlan struct {
	desired          Desired
	native           []nativeOperation
	routerAccess     *skupperv2alpha1.RouterAccess
	accesses         []*skupperv2alpha1.SecuredAccess
	certificates     []*skupperv2alpha1.Certificate
	tlsSecrets       []*corev1.Secret
	configMaps       []*corev1.ConfigMap
	recreateNative   []*unstructured.Unstructured
	deleteNative     []*unstructured.Unstructured
	deleteServices   []*corev1.Service
	deleteConfigMaps []*corev1.ConfigMap
	deleteAccesses   []*skupperv2alpha1.SecuredAccess
	failures         []siteActionResult
}

func (p *sitePlan) fail(kind, name string, err error) {
	p.failures = append(p.failures, siteActionResult{kind: kind, namespace: p.desired.Site.Namespace,
		name: name, action: "plan", outcome: "failed", err: err})
}

func (p *sitePlan) requiresRecreation() bool {
	return len(p.recreateNative) != 0
}

func planSite(s Snapshot, desired Desired, writer kubeqdr.ConfigMapWriter, applyCache *resource.SSASuccessCache) sitePlan {
	p := sitePlan{desired: desired}
	if !s.Controlled || desired.Site == nil {
		return p
	}
	p.planCleanup(s)
	if desired.DefaultAccessError != nil {
		p.fail("Site", desired.Site.Name, desired.DefaultAccessError)
	}
	p.planCertificates(s)
	p.planDefaultAccess(s)
	p.planSecuredAccess(s)
	p.planNativeResources(s, applyCache)
	p.planTLSSecrets(s)
	p.planRouterConfigs(s, writer)
	return p
}

func (p *sitePlan) planCertificates(s Snapshot) {
	desired := p.desired
	for _, intent := range desired.Certificates {
		var observed *skupperv2alpha1.Certificate
		for _, certificate := range s.Certificates {
			if certificate.Name == intent.Name {
				observed = certificate
				break
			}
		}
		object := intent.DeepCopy()
		hosts := slices.Clone(intent.Spec.Hosts)
		slices.Sort(hosts)
		if observed != nil {
			if !ownedBySite(observed, desired.Site) || observed.Annotations[certificates.SecuredAccessCertificateAnnotation] == "true" {
				p.fail("Certificate", intent.Name, fmt.Errorf("Certificate %s has conflicting ownership", intent.Name))
				continue
			}
			if observed.DeletionTimestamp != nil {
				p.fail("Certificate", intent.Name, fmt.Errorf("Certificate %s is being deleted", intent.Name))
				continue
			}
			object.ObjectMeta = *observed.ObjectMeta.DeepCopy()
			object.Status = observed.DeepCopy().Status
			observedHosts := slices.Clone(observed.Spec.Hosts)
			slices.Sort(observedHosts)
			if slices.Equal(hosts, observedHosts) {
				object.Spec.Hosts = slices.Clone(observed.Spec.Hosts)
			}
		}
		if object.Labels == nil {
			object.Labels = map[string]string{}
		}
		if object.Annotations == nil {
			object.Annotations = map[string]string{}
		}
		object.Labels["internal.skupper.io/certificate"] = "true"
		if s.Metadata != nil {
			s.Metadata.SetObjectMetadata(s.Namespace, object.Name, "Certificate", &object.ObjectMeta)
		}
		// Keep the active Site's hosts and Certificate ownership after applying metadata policy.
		const hostsPrefix = certificates.CertificateHostsAnnotationPrefix
		for key := range object.Annotations {
			if strings.HasPrefix(key, hostsPrefix) {
				delete(object.Annotations, key)
			}
		}
		object.Annotations["internal.skupper.io/controlled"] = "true"
		object.Annotations[hostsPrefix+string(desired.Site.UID)] = strings.Join(hosts, ",")
		delete(object.Annotations, certificates.SecuredAccessCertificateAnnotation)
		if observed == nil || !equality.Semantic.DeepEqual(object.ObjectMeta, observed.ObjectMeta) || !equality.Semantic.DeepEqual(object.Spec, observed.Spec) {
			p.certificates = append(p.certificates, object)
		}
	}
}

func (p *sitePlan) planDefaultAccess(s Snapshot) {
	desired := p.desired
	if desired.DefaultAccess != nil {
		var observed *skupperv2alpha1.RouterAccess
		for _, access := range s.RouterAccesses {
			if access.Name == desired.DefaultAccess.Name {
				observed = access
				break
			}
		}
		object := desired.DefaultAccess.DeepCopy()
		if observed != nil {
			object.ObjectMeta = *observed.ObjectMeta.DeepCopy()
		}
		if object.Annotations == nil {
			object.Annotations = map[string]string{}
		}
		for key, value := range desired.DefaultAccess.Annotations {
			object.Annotations[key] = value
		}
		if s.Metadata != nil {
			s.Metadata.SetObjectMetadata(s.Namespace, object.Name, "RouterAccess", &object.ObjectMeta)
		}
		if observed == nil || !equality.Semantic.DeepEqual(object.ObjectMeta, observed.ObjectMeta) || !routerAccessSpecEqual(object.Spec, observed.Spec) {
			p.routerAccess = object
		}
	}
}

func (p *sitePlan) planSecuredAccess(s Snapshot) {
	desired := p.desired
	for _, intent := range desired.Accesses {
		var observed *skupperv2alpha1.SecuredAccess
		for _, access := range s.Accesses {
			if access.Name == intent.Name {
				observed = access
				break
			}
		}
		object := intent.DeepCopy()
		if observed != nil {
			// Wait for the default RouterAccess UID before updating its SecuredAccess.
			if len(intent.OwnerReferences) == 1 && intent.OwnerReferences[0].UID == "" {
				continue
			}
			if !reflect.DeepEqual(observed.OwnerReferences, intent.OwnerReferences) {
				p.fail("SecuredAccess", intent.Name, fmt.Errorf("SecuredAccess %s has conflicting ownership", intent.Name))
				continue
			}
			object.ObjectMeta = *observed.ObjectMeta.DeepCopy()
			object.Status = observed.DeepCopy().Status
		}
		if object.Annotations == nil {
			object.Annotations = map[string]string{}
		}
		for key, value := range intent.Annotations {
			object.Annotations[key] = value
		}
		if s.Metadata != nil {
			s.Metadata.SetObjectMetadata(s.Namespace, object.Name, "SecuredAccess", &object.ObjectMeta)
		}
		if observed == nil || !equality.Semantic.DeepEqual(object.ObjectMeta, observed.ObjectMeta) || !reflect.DeepEqual(object.Spec, observed.Spec) {
			p.accesses = append(p.accesses, object)
		}
	}
}

func (p *sitePlan) planNativeResources(s Snapshot, applyCache *resource.SSASuccessCache) {
	desired := p.desired
	for _, object := range desired.Native {
		observed, err := s.observedNative(object)
		operation := nativeOperation{observed: observed, desired: object, err: err}
		if err == nil {
			operation.err = desired.NativeErrors[object.GetKind()+"/"+object.GetName()]
		}
		if operation.err == nil && observed != nil && !ownedBySite(observed, desired.Site) {
			operation.err = fmt.Errorf("%s %s has conflicting ownership", object.GetKind(), object.GetName())
		}
		if operation.err == nil && observed != nil && object.GetKind() == "Deployment" {
			selector, _, err := unstructured.NestedStringMap(observed.Object, "spec", "selector", "matchLabels")
			operation.err = err
			if err == nil {
				if _, legacy := selector["skupper.io/group"]; legacy {
					p.recreateNative = append(p.recreateNative, observed.DeepCopy())
					continue
				}
			}
		}
		if operation.err == nil {
			var applied bool
			applied, operation.err = applyCache.Applied(observed, object)
			operation.required = !applied
		}
		if operation.err == nil && operation.required {
			operation.handoff, operation.err = resources.NativeOwnershipHandoff(observed, "skupper-controller")
		}
		p.native = append(p.native, operation)
	}
}

func (p *sitePlan) planTLSSecrets(s Snapshot) {
	for _, name := range slices.Sorted(maps.Keys(p.desired.TLSSecrets)) {
		secret := p.desired.TLSSecrets[name]
		if !reflect.DeepEqual(secret, s.Secrets[name]) {
			p.tlsSecrets = append(p.tlsSecrets, secret.DeepCopy())
		}
	}
}

func (p *sitePlan) planRouterConfigs(s Snapshot, writer kubeqdr.ConfigMapWriter) {
	desired := p.desired
	for _, group := range desired.Groups {
		observed := s.ConfigMaps[group]
		var cm *corev1.ConfigMap
		if observed != nil {
			if !ownedBySite(observed, desired.Site) {
				p.fail("ConfigMap", group, fmt.Errorf("ConfigMap %s has conflicting ownership", group))
				continue
			}
			cm = observed.DeepCopy()
		} else {
			cm = &corev1.ConfigMap{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ConfigMap"}, ObjectMeta: metav1.ObjectMeta{
				Namespace: s.Namespace, Name: group, OwnerReferences: []metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: desired.Site.Name, UID: desired.Site.UID}},
			}}
		}
		if cm.Labels == nil {
			cm.Labels = map[string]string{}
		}
		cm.Labels["internal.skupper.io/router-config"] = ""
		if s.Metadata != nil {
			s.Metadata.SetObjectMetadata(s.Namespace, group, "ConfigMap", &cm.ObjectMeta)
		}
		matches, err := writer.MatchesConfigMap(desired.Configs[group], observed)
		if err != nil {
			p.fail("ConfigMap", group, err)
			continue
		}
		if !matches {
			if err := writer.WriteConfigMap(desired.Configs[group], cm); err != nil {
				p.fail("ConfigMap", group, err)
				continue
			}
		}
		// Semantic equality treats empty policy metadata maps as equal to omitted stored maps.
		if observed == nil || !equality.Semantic.DeepEqual(observed, cm) {
			p.configMaps = append(p.configMaps, cm)
		}
	}
}

func (p *sitePlan) planCleanup(s Snapshot) {
	nativeNames := map[string]bool{}
	serviceNames := map[string]bool{}
	for _, object := range p.desired.Native {
		nativeNames[object.GetKind()+"/"+object.GetName()] = true
		if object.GetKind() == "Service" {
			serviceNames[object.GetName()] = true
		}
	}
	for _, gvr := range siteNativeResources {
		for _, name := range slices.Sorted(maps.Keys(s.Native[gvr])) {
			object := s.Native[gvr][name]
			if !ownedBySite(object, p.desired.Site) || nativeNames[object.GetKind()+"/"+name] {
				continue
			}
			if object.GetKind() == "Deployment" {
				if name == "skupper-router" || name == "skupper-router-2" {
					p.deleteNative = append(p.deleteNative, object.DeepCopy())
				}
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.Services)) {
		service := s.Services[name]
		if serviceNames[name] || !ownedBySite(service, p.desired.Site) {
			continue
		}
		if isListenerService(service) {
			p.deleteServices = append(p.deleteServices, service.DeepCopy())
		}
	}
	for _, name := range slices.Sorted(maps.Keys(s.ConfigMaps)) {
		cm := s.ConfigMaps[name]
		_, marked := cm.Labels["internal.skupper.io/router-config"]
		if marked && ownedBySite(cm, p.desired.Site) && p.desired.Configs[name] == nil {
			p.deleteConfigMaps = append(p.deleteConfigMaps, cm.DeepCopy())
		}
	}
	accessNames := map[string]bool{}
	for _, access := range p.desired.Accesses {
		accessNames[access.Name] = true
	}
	for _, access := range s.Accesses {
		if accessNames[access.Name] || len(access.OwnerReferences) != 1 {
			continue
		}
		ref := access.OwnerReferences[0]
		if ref.APIVersion != "skupper.io/v2alpha1" || ref.Kind != "RouterAccess" || ref.UID == "" || ref.Name == "" ||
			access.Annotations["internal.skupper.io/routeraccess"] != ref.Name || access.Annotations["internal.skupper.io/controlled"] != "true" ||
			access.Spec.Selector["skupper.io/component"] != "router" || (access.Name != ref.Name && access.Name != ref.Name+"-2") {
			continue
		}
		stillExists := false
		for _, definition := range s.RouterAccesses {
			if definition.UID == ref.UID && definition.Name == ref.Name {
				stillExists = true
				break
			}
		}
		// Cache absence cannot prove owner deletion. Kubernetes GC retires
		// absent authors; only an observed author can retire its HA output.
		if stillExists {
			p.deleteAccesses = append(p.deleteAccesses, access.DeepCopy())
		}
	}
}
