package site

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/skupperproject/skupper/internal/kube/site/resources"
	"github.com/skupperproject/skupper/internal/kube/site/sizing"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// Desired includes definitions authored by Site
type Desired struct {
	RoutingDesired
	Native             []*unstructured.Unstructured
	NativeErrors       map[string]error // output-local authorization/metadata failures
	DefaultAccess      *skupperv2alpha1.RouterAccess
	DefaultAccessError error
	LinkAccessError    error
	Accesses           []*skupperv2alpha1.SecuredAccess
	Certificates       []*skupperv2alpha1.Certificate
	SizingError        error // invalid entries retain default sizing
}

// Derive is the namespace Site's pure input-to-intent boundary.
func Derive(s Snapshot) (Desired, error) {
	d := Desired{}
	active, err := s.ActiveSite()
	if err != nil {
		return d, err
	}
	if active != nil {
		var current *skupperv2alpha1.RouterAccess
		for _, access := range s.RouterAccesses {
			if access.Name == "skupper-router" {
				current = access
				break
			}
		}
		if active.Spec.LinkAccess != "" && active.Spec.LinkAccess != "none" {
			if active.Spec.Edge {
				d.LinkAccessError = fmt.Errorf("Incoming link access is not supported on an edge Site; set spec.linkAccess to \"none\"")
			} else if current != nil && !ownedBySite(current, active) {
				d.DefaultAccessError = fmt.Errorf("default RouterAccess was not authored: name is occupied")
			} else {
				d.DefaultAccess = defaultRouterAccess(active, current)
				// Include implicit access immediately; only observed definitions
				// receive status writes. Never overwrite a foreign definition.
				s.RouterAccesses = slices.Clone(s.RouterAccesses)
				if current != nil {
					s.RouterAccesses = slices.DeleteFunc(s.RouterAccesses, func(a *skupperv2alpha1.RouterAccess) bool { return a.Name == current.Name })
				}
				s.RouterAccesses = append(s.RouterAccesses, d.DefaultAccess)
			}
		}
	}
	d.RoutingDesired, err = DeriveRouting(s)
	if err != nil || d.Site == nil {
		return d, err
	}
	refs := []metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: d.Site.Name, UID: d.Site.UID}}
	certificate := func(name string, spec skupperv2alpha1.CertificateSpec) {
		d.Certificates = append(d.Certificates, &skupperv2alpha1.Certificate{
			ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: name, OwnerReferences: slices.Clone(refs)}, Spec: spec,
		})
	}
	certificate("skupper-site-ca", skupperv2alpha1.CertificateSpec{Subject: d.Site.Name + " site CA", Signing: true})
	certificate("skupper-local-ca", skupperv2alpha1.CertificateSpec{Subject: d.Site.Name + " local CA", Signing: true})
	certificate("skupper-local-server", skupperv2alpha1.CertificateSpec{
		Ca: "skupper-local-ca", Subject: "skupper-router-local", Server: true,
		Hosts: []string{"skupper-router-local", "skupper-router-local." + s.Namespace, "skupper-router-local." + s.Namespace + ".svc.cluster.local"},
	})
	for i, group := range d.Groups {
		for _, access := range s.RouterAccesses {
			if d.RouterAccessErrors[access.Name] != nil {
				continue
			}
			name := access.Name
			if i > 0 {
				name = fmt.Sprintf("%s-%d", name, i+1)
			}
			d.Accesses = append(d.Accesses, &skupperv2alpha1.SecuredAccess{
				TypeMeta: metav1.TypeMeta{APIVersion: "skupper.io/v2alpha1", Kind: "SecuredAccess"},
				ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: name,
					OwnerReferences: routerAccessOwner(access), Annotations: map[string]string{
						"internal.skupper.io/controlled": "true", "internal.skupper.io/routeraccess": access.Name,
					}},
				Spec: asSecuredAccessSpec(access, group, d.Site.DefaultIssuer()),
			})
		}
	}
	var size sizing.Sizing
	if s.Sizing != nil {
		size, d.SizingError = s.Sizing.GetSizing(d.Site)
	}
	for _, group := range d.Groups {
		objects, err := resources.Derive(d.Site, group, size, s.DisableSecurityContext, s.RouterImage, s.AdaptorImage)
		if err != nil {
			return d, err
		}
		for _, object := range objects {
			// Both HA deployments share the one local Service.
			if group != d.Groups[0] && object.GetKind() == "Service" {
				continue
			}
			d.Native = append(d.Native, object)
		}
	}
	if d.Site.Spec.ServiceAccount == "" {
		metadata := metav1.ObjectMeta{Namespace: s.Namespace, Name: "skupper-router", OwnerReferences: refs}
		for _, object := range []runtime.Object{
			&rbacv1.Role{TypeMeta: metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "Role"}, ObjectMeta: metadata, Rules: routerRoleRules()},
			&corev1.ServiceAccount{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "ServiceAccount"}, ObjectMeta: metadata},
			&rbacv1.RoleBinding{TypeMeta: metav1.TypeMeta{APIVersion: rbacv1.SchemeGroupVersion.String(), Kind: "RoleBinding"}, ObjectMeta: metadata,
				RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: "skupper-router"},
				// Preserve the legacy same-namespace subject representation. This
				// list is atomic; spelling out its namespace would conflict with
				// the old Update manager even though authorization is equivalent.
				Subjects: []rbacv1.Subject{{Kind: "ServiceAccount", Name: "skupper-router"}}},
		} {
			value, err := runtime.DefaultUnstructuredConverter.ToUnstructured(object)
			if err != nil {
				return d, err
			}
			unstructured.RemoveNestedField(value, "metadata", "creationTimestamp")
			d.Native = append(d.Native, &unstructured.Unstructured{Object: value})
		}
	}
	for _, host := range slices.Sorted(maps.Keys(d.Exposures)) {
		exposure := d.Exposures[host]
		names := slices.Sorted(maps.Keys(exposure.Ports))
		if len(names) == 0 {
			continue
		}
		var ports []corev1.ServicePort
		byName := toServicePorts(exposure.Ports)
		for _, name := range names {
			ports = append(ports, byName[name])
		}
		service := &corev1.Service{TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Service"},
			ObjectMeta: metav1.ObjectMeta{Namespace: s.Namespace, Name: host, OwnerReferences: refs,
				Labels: map[string]string{"internal.skupper.io/listener": names[0]}, Annotations: map[string]string{"internal.skupper.io/controlled": "true"}},
			Spec: corev1.ServiceSpec{Selector: getLabelsForRouter(), Ports: ports},
		}
		value, err := runtime.DefaultUnstructuredConverter.ToUnstructured(service)
		if err != nil {
			return d, err
		}
		unstructured.RemoveNestedField(value, "status")
		unstructured.RemoveNestedField(value, "metadata", "creationTimestamp")
		d.Native = append(d.Native, &unstructured.Unstructured{Object: value})
	}
	d.NativeErrors = map[string]error{}
	for _, object := range d.Native {
		observed, err := s.observedNative(object)
		if err == nil && observed != nil && !ownedBySite(observed, d.Site) {
			err = fmt.Errorf("%s %s has conflicting ownership", object.GetKind(), object.GetName())
		}
		if err == nil {
			err = s.applyNativeMetadata(object, observed)
		}
		if err == nil && object.GetKind() == "Service" {
			if exposure := d.Exposures[object.GetName()]; exposure != nil {
				annotations := object.GetAnnotations()
				if annotations == nil {
					annotations = map[string]string{}
				}
				for key := range annotations {
					if strings.HasPrefix(key, listenerClaimAnnotationPrefix) {
						delete(annotations, key)
					}
				}
				for _, port := range exposure.Ports {
					annotations[listenerClaimAnnotationPrefix+strconv.Itoa(port.Port)] = d.portClaims[object.GetName()+"/"+strconv.Itoa(port.Port)]
				}
				object.SetAnnotations(annotations)
			}
		}
		if err != nil {
			d.NativeErrors[object.GetKind()+"/"+object.GetName()] = err
		}
	}
	return d, nil
}

func defaultRouterAccess(site *skupperv2alpha1.Site, current *skupperv2alpha1.RouterAccess) *skupperv2alpha1.RouterAccess {
	accessType := site.Spec.LinkAccess
	if accessType == "default" {
		accessType = ""
	}
	desired := &skupperv2alpha1.RouterAccess{
		TypeMeta: metav1.TypeMeta{APIVersion: "skupper.io/v2alpha1", Kind: "RouterAccess"},
		ObjectMeta: metav1.ObjectMeta{Namespace: site.Namespace, Name: "skupper-router",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "skupper.io/v2alpha1", Kind: "Site", Name: site.Name, UID: site.UID}},
			Annotations:     map[string]string{"internal.skupper.io/controlled": "true"}},
		Spec: skupperv2alpha1.RouterAccessSpec{AccessType: accessType, TlsCredentials: "skupper-site-server", Issuer: "skupper-site-ca", GenerateTlsCredentials: true,
			Roles: []skupperv2alpha1.RouterAccessRole{{Name: "inter-router", Port: 55671}, {Name: "edge", Port: 45671}}, Settings: routerAccessSettingsMerge(site, current)},
	}
	if current != nil {
		desired.UID = current.UID
		desired.Status = current.DeepCopy().Status
	}
	return desired
}

func nativeResource(object *unstructured.Unstructured) schema.GroupVersionResource {
	resource, _ := meta.UnsafeGuessKindToResource(object.GroupVersionKind())
	return resource
}

func (s Snapshot) observedNative(desired *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if desired.GetKind() == "Service" {
		if observed := s.Services[desired.GetName()]; observed != nil {
			value, err := runtime.DefaultUnstructuredConverter.ToUnstructured(observed)
			if err != nil {
				return nil, err
			}
			object := &unstructured.Unstructured{Object: value}
			object.SetAPIVersion("v1")
			object.SetKind("Service")
			return object, nil
		}
		return nil, nil
	}
	return s.Native[nativeResource(desired)][desired.GetName()], nil
}

func (s Snapshot) applyNativeMetadata(desired, observed *unstructured.Unstructured) error {
	if s.Metadata == nil || (desired.GetKind() != "Deployment" && desired.GetKind() != "Service") {
		return nil
	}
	policyName := desired.GetName()
	if desired.GetKind() == "Deployment" {
		policyName = "skupper-router"
	}
	metadata := metav1.ObjectMeta{Labels: map[string]string{}, Annotations: map[string]string{}}
	if observed != nil {
		maps.Copy(metadata.Labels, observed.GetLabels())
		maps.Copy(metadata.Annotations, observed.GetAnnotations())
	}
	maps.Copy(metadata.Labels, desired.GetLabels())
	maps.Copy(metadata.Annotations, desired.GetAnnotations())
	applied := s.Metadata.ApplyObjectMetadata(s.Namespace, policyName, desired.GetKind(), &metadata)
	labels, annotations := desired.GetLabels(), desired.GetAnnotations()
	if labels == nil {
		labels = map[string]string{}
	}
	if annotations == nil {
		annotations = map[string]string{}
	}
	maps.Copy(labels, applied.Labels)
	maps.Copy(annotations, applied.Annotations)
	if len(labels) != 0 {
		desired.SetLabels(labels)
	}
	if len(annotations) != 0 {
		desired.SetAnnotations(annotations)
	}
	if desired.GetKind() != "Deployment" {
		return nil
	}
	var podMetadata metav1.ObjectMeta
	if observed != nil {
		value, _, err := unstructured.NestedMap(observed.Object, "spec", "template", "metadata")
		if err != nil {
			return err
		}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(value, &podMetadata); err != nil {
			return err
		}
	}
	value, _, err := unstructured.NestedMap(desired.Object, "spec", "template", "metadata")
	if err != nil {
		return err
	}
	var authored metav1.ObjectMeta
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(value, &authored); err != nil {
		return err
	}
	if podMetadata.Labels == nil {
		podMetadata.Labels = map[string]string{}
	}
	if podMetadata.Annotations == nil {
		podMetadata.Annotations = map[string]string{}
	}
	maps.Copy(podMetadata.Labels, authored.Labels)
	maps.Copy(podMetadata.Annotations, authored.Annotations)
	applied = s.Metadata.ApplyPodObjectMetadata(s.Namespace, policyName, "Deployment", &podMetadata)
	if authored.Labels == nil {
		authored.Labels = map[string]string{}
	}
	if authored.Annotations == nil {
		authored.Annotations = map[string]string{}
	}
	maps.Copy(authored.Labels, applied.Labels)
	maps.Copy(authored.Annotations, applied.Annotations)
	value, err = runtime.DefaultUnstructuredConverter.ToUnstructured(&authored)
	if err != nil {
		return err
	}
	unstructured.RemoveNestedField(value, "creationTimestamp")
	return unstructured.SetNestedMap(desired.Object, value, "spec", "template", "metadata")
}
