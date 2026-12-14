package site

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/skupperproject/skupper/api/types"
	"github.com/skupperproject/skupper/internal/qdr"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const SSL_PROFILE_PATH = "/etc/skupper-router-certs"
const PROXY_PROFILE_PATH = "/etc/skupper-router-proxies"

func multiKeyListenerPortName(name string) string {
	return "multiaddress-" + name
}

func initialRouterConfig(definition *skupperv2alpha1.Site, version string) *qdr.RouterConfig {
	// Keep IsNotProtectedListener in sync with these reserved listeners.
	rc := qdr.InitialConfig(definition.Name+"-${HOSTNAME}", definition.GetSiteId(), version, definition.Spec.Edge, 3)
	rc.AddAddress(qdr.Address{
		Prefix:       "mc",
		Distribution: "multicast",
	})
	rc.AddHealthAndMetricsListener(9090)
	rc.AddListener(qdr.Listener{
		Name: "amqp",
		Host: "localhost",
		Port: 5672,
	})
	rc.AddSslProfile(qdr.ConfigureSslProfile("skupper-local-server", SSL_PROFILE_PATH, true))
	rc.AddListener(qdr.Listener{
		Name:             "amqps",
		Port:             5671,
		SslProfile:       "skupper-local-server",
		SaslMechanisms:   "EXTERNAL",
		AuthenticatePeer: true,
	})
	return &rc
}

// routerAccessSettingsMerge copies existing RouterAccess settings, then applies
// site.spec.settings.ingressClassName when that key is present (non-empty sets,
// empty string clears). Other RouterAccess-only settings are preserved.
func routerAccessSettingsMerge(site *skupperv2alpha1.Site, current *skupperv2alpha1.RouterAccess) map[string]string {
	const ingressClassKey = "ingressClassName"
	out := map[string]string{}
	if current != nil && current.Spec.Settings != nil {
		for k, v := range current.Spec.Settings {
			out[k] = v
		}
	}
	if site.Spec.Settings != nil {
		if v, ok := site.Spec.Settings[ingressClassKey]; ok {
			v = strings.TrimSpace(v)
			if v != "" {
				out[ingressClassKey] = v
			} else {
				delete(out, ingressClassKey)
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// routerAccessSpecEqual compares RouterAccess specs treating nil and empty Settings as equal.
// Kubernetes/client round-trips often produce map[string]string{} where we use nil, which would
// otherwise cause endless RouterAccess updates.
func routerAccessSpecEqual(a, b skupperv2alpha1.RouterAccessSpec) bool {
	aCopy, bCopy := a, b
	if len(aCopy.Settings) == 0 {
		aCopy.Settings = nil
	}
	if len(bCopy.Settings) == 0 {
		bCopy.Settings = nil
	}
	return reflect.DeepEqual(aCopy, bCopy)
}

func routerRoleRules() []rbacv1.PolicyRule {
	return []rbacv1.PolicyRule{
		{
			Verbs:     []string{"get", "list", "watch"},
			APIGroups: []string{""},
			Resources: []string{"secrets", "pods"},
		},
		{
			Verbs:     []string{"get", "list", "watch", "create", "update", "delete"},
			APIGroups: []string{""},
			Resources: []string{"configmaps"},
		},
		{
			Verbs:     []string{"get"},
			APIGroups: []string{"apps"},
			Resources: []string{"deployments"},
		},
		//needed for redeeming token claims
		{
			Verbs:     []string{"update", "delete"},
			APIGroups: []string{""},
			Resources: []string{"secrets"},
		},
		//needed for determining token urls
		{
			Verbs:     []string{"get", "list", "watch"},
			APIGroups: []string{""},
			Resources: []string{"services"},
		},
		//needed for leader election
		{
			Verbs:     []string{"get", "list", "watch", "create", "update", "delete"},
			APIGroups: []string{"coordination.k8s.io"},
			Resources: []string{"leases"},
		},
		{
			Verbs:     []string{"get", "list", "watch"},
			APIGroups: []string{"skupper.io"},
			Resources: []string{"connectors"},
		},
	}
}

func isListenerService(svc *corev1.Service) bool {
	if svc.Annotations == nil || svc.Labels == nil {
		return false
	}
	if _, ok := svc.Annotations["internal.skupper.io/controlled"]; !ok {
		return false
	}
	if _, ok := svc.Labels["internal.skupper.io/listener"]; !ok {
		return false
	}
	return true
}

func asSecuredAccessSpec(routerAccess *skupperv2alpha1.RouterAccess, group string, defaultIssuer string) skupperv2alpha1.SecuredAccessSpec {
	issuer := ""
	if routerAccess.Spec.GenerateTlsCredentials {
		issuer = routerAccess.Spec.Issuer
		if issuer == "" {
			issuer = defaultIssuer
		}
	}
	spec := skupperv2alpha1.SecuredAccessSpec{
		AccessType: routerAccess.Spec.AccessType,
		Selector: map[string]string{
			"skupper.io/component": "router",
		},
		Certificate: routerAccess.Spec.TlsCredentials,
		Issuer:      issuer,
	}
	if len(routerAccess.Spec.Settings) != 0 {
		spec.Settings = routerAccess.Spec.Settings
	}
	if group != "" {
		//add extra label to allow for distinct sets of routers in EnableHA
		spec.Selector["skupper.io/group"] = group
	}
	for _, role := range routerAccess.Spec.Roles {
		spec.Ports = append(spec.Ports, skupperv2alpha1.SecuredAccessPort{
			Name:       role.Name,
			Port:       role.Port,
			TargetPort: role.Port,
			Protocol:   "TCP",
		})
	}
	return spec
}

func podState(pod *corev1.Pod) skupperv2alpha1.ConditionState {
	for _, c := range pod.Status.Conditions {
		if c.Status == corev1.ConditionFalse {
			return skupperv2alpha1.PendingCondition(c.Message)
		}
	}
	return skupperv2alpha1.PendingCondition(fmt.Sprintf("Pod %s not ready", pod.Name))
}

func getLabelsForRouter() map[string]string {
	return map[string]string{
		"application":          types.TransportDeploymentName,
		"skupper.io/component": "router",
	}
}

func routerAccessOwner(ra *skupperv2alpha1.RouterAccess) []metav1.OwnerReference {
	return []metav1.OwnerReference{
		{
			Kind:       "RouterAccess",
			APIVersion: "skupper.io/v2alpha1",
			Name:       ra.Name,
			UID:        ra.ObjectMeta.UID,
		},
	}
}
