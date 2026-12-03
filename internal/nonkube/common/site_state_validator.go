package common

import (
	"fmt"
	"net"
	"regexp"
	"slices"

	"github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	"github.com/skupperproject/skupper/pkg/nonkube/api"
	corev1 "k8s.io/api/core/v1"
)

var (
	validLinkAccessRoles = []string{"edge", "inter-router"}
	validSiteModes       = []v2alpha1.SiteMode{
		v2alpha1.SiteModeDedicated,
		v2alpha1.SiteModeTransit,
		v2alpha1.SiteModeShared,
	}
	rfc1123Regex         = regexp.MustCompile("^[a-z0-9]([-a-z0-9]*[a-z0-9])?$")
	hostnameRfc1123Regex = regexp.MustCompile(`^[a-z0-9]+([-.]{1}[a-z0-9]+)*$`)
)

const (
	rfc1123Error = `a lowercase RFC 1123 name must consist of lower case alphanumeric characters or '-', and must start and end with an alphanumeric character (e.g. 'my-name',  or '123-abc', regex used for validation is '[a-z0-9]([-a-z0-9]*[a-z0-9])?')`
)

type SiteStateValidator struct{}

// Validate provides a common validation for non-kubernetes sites
// which do not benefit from the Kubernetes API. The goal is not
// to validate the site state against the spec (CRD), but to a more
// basic level, like to ensure that mandatory fields for each resource are
// populated and users will be able to operate the non-k8s site.
func (s *SiteStateValidator) Validate(desiredState, currentState *api.SiteState) error {
	var err error
	if err = s.validateSite(desiredState.Site, currentState); err != nil {
		return err
	}
	if err = s.validateRouterAccesses(desiredState.RouterAccesses); err != nil {
		return err
	}
	if err = s.validateLinks(desiredState.Links, desiredState.Secrets); err != nil {
		return err
	}
	if err = s.validateClaims(desiredState.Claims); err != nil {
		return err
	}
	if err = s.validateGrants(desiredState.Grants); err != nil {
		return err
	}
	if err = s.validateListeners(desiredState.Listeners); err != nil {
		return err
	}
	if err = s.validateConnectors(desiredState.Connectors); err != nil {
		return err
	}
	if err = s.validateMultiKeyListeners(desiredState.MultiKeyListeners, desiredState.Listeners, currentState); err != nil {
		return err
	}

	return nil
}

// validateSite checks site name, namespace, spec.mode constraints, and edge/HA mutual exclusion.
func (s *SiteStateValidator) validateSite(site *v2alpha1.Site, currentSiteState *api.SiteState) error {
	namespace := site.Namespace
	if namespace != "" {
		if err := ValidateName(namespace); err != nil {
			return fmt.Errorf("invalid namespace %q: %w", namespace, err)
		}
	}
	if err := ValidateName(site.Name); err != nil {
		return fmt.Errorf("invalid site name: %w", err)
	}
	if site.Spec.Mode != nil && !slices.Contains(validSiteModes, *site.Spec.Mode) {
		return fmt.Errorf("invalid site %q: invalid spec.mode %q (allowed values: %s)", site.Name, *site.Spec.Mode, validSiteModes)
	}
	if site.Spec.Edge && site.Spec.Mode != nil && *site.Spec.Mode != v2alpha1.SiteModeDedicated {
		return fmt.Errorf("invalid site %q: spec.edge is only allowed when spec.mode is unset or 'dedicated' (other modes manage router mode automatically)", site.Name)
	}
	if currentSiteState != nil && currentSiteState.Site != nil {
		curMode := currentSiteState.Site.Spec.Mode
		newMode := site.Spec.Mode
		if (curMode == nil) != (newMode == nil) || (curMode != nil && *curMode != *newMode) {
			return fmt.Errorf("invalid site %q: spec.mode is immutable", site.Name)
		}
	}
	if site.Spec.IsEdge() && site.Spec.HA {
		return fmt.Errorf("invalid site %q: edge sites cannot have HA enabled", site.Name)
	}
	return nil
}

func (s *SiteStateValidator) validateRouterAccesses(routerAccesses map[string]*v2alpha1.RouterAccess) error {
	for _, routerAccess := range routerAccesses {
		if err := ValidateName(routerAccess.Name); err != nil {
			return fmt.Errorf("invalid router access name: %w", err)
		}
		if routerAccess.Spec.TlsCredentials != "" {
			if err := ValidateName(routerAccess.Spec.TlsCredentials); err != nil {
				return fmt.Errorf("invalid router access tls credentials: %w", err)
			}
		}
		if len(routerAccess.Spec.Roles) == 0 {
			return fmt.Errorf("invalid router access: %s - roles are required", routerAccess.Name)
		}
		for _, role := range routerAccess.Spec.Roles {
			if !slices.Contains(validLinkAccessRoles, role.Name) {
				return fmt.Errorf("invalid router access: %s - invalid role: %s (valid roles: %s)",
					routerAccess.Name, role.Name, validLinkAccessRoles)
			}
		}
	}
	return nil
}

// validateLinks checks that each Link references valid TLS and proxy secrets.
func (s *SiteStateValidator) validateLinks(links map[string]*v2alpha1.Link, secrets map[string]*corev1.Secret) error {
	if links == nil || len(links) == 0 {
		return nil
	}
	if secrets == nil || len(secrets) == 0 {
		return fmt.Errorf("unable to process links (no secrets found)")
	}
	for linkName, link := range links {
		if err := ValidateName(link.Name); err != nil {
			return fmt.Errorf("invalid link name: %w", err)
		}
		secretName := link.Spec.TlsCredentials
		if _, ok := secrets[secretName]; !ok {
			return fmt.Errorf("invalid link %q - secret %q not found", linkName, secretName)
		}
		proxySecretName := link.Spec.GetProxyConfiguration()
		if proxySecretName != "" {
			if err := ValidateName(proxySecretName); err != nil {
				return fmt.Errorf("invalid link %q - invalid proxy secret name: %w", linkName, err)
			}
			if _, ok := secrets[proxySecretName]; !ok {
				return fmt.Errorf("invalid link %q - proxy secret %q not found", linkName, proxySecretName)
			}
		}
	}
	return nil
}

func (s *SiteStateValidator) validateClaims(claims map[string]*v2alpha1.AccessToken) error {
	for _, claim := range claims {
		if err := ValidateName(claim.Name); err != nil {
			return fmt.Errorf("invalid access token name: %w", err)
		}
	}
	return nil
}

func (s *SiteStateValidator) validateGrants(grants map[string]*v2alpha1.AccessGrant) error {
	for _, grant := range grants {
		if err := ValidateName(grant.Name); err != nil {
			return fmt.Errorf("invalid grant name: %w", err)
		}
	}
	return nil
}

func (s *SiteStateValidator) validateListeners(listeners map[string]*v2alpha1.Listener) error {
	hostPorts := map[string][]int{}
	for name, listener := range listeners {
		if err := ValidateName(listener.Name); err != nil {
			return fmt.Errorf("invalid listener name: %w", err)
		}
		if listener.Spec.Host == "" || listener.Spec.Port == 0 {
			return fmt.Errorf("invalid listener: %s - host and port are required", listener.Name)
		}
		ip := net.ParseIP(listener.Spec.Host)
		validHostname := hostnameRfc1123Regex.MatchString(listener.Spec.Host)
		if ip == nil && !validHostname {
			return fmt.Errorf("invalid listener host: %s - a valid IP address or hostname is expected (listener: %q)", listener.Spec.Host, name)
		}
		if slices.Contains(hostPorts[listener.Spec.Host], listener.Spec.Port) {
			return fmt.Errorf("port %d is already mapped for host %q (listener: %q)", listener.Spec.Port, listener.Spec.Host, name)
		}
		if listener.Spec.RoutingKey == "" {
			return fmt.Errorf("routingKey is missing for listener: %s", listener.Name)
		}
		hostPorts[listener.Spec.Host] = append(hostPorts[listener.Spec.Host], listener.Spec.Port)
	}
	return nil
}

func (s *SiteStateValidator) validateConnectors(connectors map[string]*v2alpha1.Connector) error {
	for _, connector := range connectors {
		if err := ValidateName(connector.Name); err != nil {
			return fmt.Errorf("invalid connector name: %w", err)
		}
		if connector.Spec.Host == "" || connector.Spec.Port == 0 {
			return fmt.Errorf("connector host and port are required (connector: %q)", connector.Name)
		}
		ip := net.ParseIP(connector.Spec.Host)
		validHostname := hostnameRfc1123Regex.MatchString(connector.Spec.Host)
		if ip == nil && !validHostname {
			return fmt.Errorf("invalid connector host: %s - a valid IP address or hostname is expected (connector: %q)", connector.Spec.Host, connector.Name)
		}
		if connector.Spec.RoutingKey == "" {
			return fmt.Errorf("routingKey is missing for connector: %s", connector.Name)
		}
	}
	return nil
}

func (s *SiteStateValidator) validateMultiKeyListeners(multiKeyListeners map[string]*v2alpha1.MultiKeyListener, listeners map[string]*v2alpha1.Listener, currentSiteState *api.SiteState) error {
	// collect host:port pairs already used by listeners
	hostPorts := map[string][]int{}
	for _, listener := range listeners {
		hostPorts[listener.Spec.Host] = append(hostPorts[listener.Spec.Host], listener.Spec.Port)
	}
	for name, mkl := range multiKeyListeners {
		if err := ValidateName(mkl.Name); err != nil {
			return fmt.Errorf("invalid multikeylistener name: %w", err)
		}
		if mkl.Spec.Host == "" || mkl.Spec.Port == 0 {
			return fmt.Errorf("invalid multikeylistener: %s - host and port are required", mkl.Name)
		}
		ip := net.ParseIP(mkl.Spec.Host)
		validHostname := hostnameRfc1123Regex.MatchString(mkl.Spec.Host)
		if ip == nil && !validHostname {
			return fmt.Errorf("invalid multikeylistener host: %s - a valid IP address or hostname is expected (multikeylistener: %q)", mkl.Spec.Host, name)
		}
		if slices.Contains(hostPorts[mkl.Spec.Host], mkl.Spec.Port) {
			return fmt.Errorf("port %d is already mapped for host %q (multikeylistener: %q)", mkl.Spec.Port, mkl.Spec.Host, name)
		}
		hostPorts[mkl.Spec.Host] = append(hostPorts[mkl.Spec.Host], mkl.Spec.Port)
		if mkl.Spec.Strategy.Priority == nil && mkl.Spec.Strategy.Weighted == nil {
			return fmt.Errorf("invalid multikeylistener: %s - either strategy.priority or strategy.weighted is required", mkl.Name)
		} else if mkl.Spec.Strategy.Priority != nil && mkl.Spec.Strategy.Weighted != nil {
			return fmt.Errorf("invalid multikeylistener: %s - only one of strategy.priority or strategy.weighted must be defined", mkl.Name)
		}
		if mkl.Spec.Strategy.Priority != nil {
			if len(mkl.Spec.Strategy.Priority.RoutingKeys) == 0 {
				return fmt.Errorf("invalid multikeylistener: %s - routingKeys must not be empty", mkl.Name)
			}
			for _, key := range mkl.Spec.Strategy.Priority.RoutingKeys {
				if key == "" {
					return fmt.Errorf("invalid multikeylistener: %s - routingKey must not be empty", mkl.Name)
				}
			}
		}
		if mkl.Spec.Strategy.Weighted != nil {
			if len(mkl.Spec.Strategy.Weighted.RoutingKeys) == 0 {
				return fmt.Errorf("invalid multikeylistener: %s - routingKeys must not be empty", mkl.Name)
			}
			for key, weight := range mkl.Spec.Strategy.Weighted.RoutingKeys {
				if key == "" {
					return fmt.Errorf("invalid multikeylistener: %s - routingKey must not be empty", mkl.Name)
				}
				if weight <= 0 {
					return fmt.Errorf("invalid multikeylistener: %s - weight value must be positive", mkl.Name)
				}
			}
		}
		if currentSiteState != nil {
			if curMkl, ok := currentSiteState.MultiKeyListeners[name]; ok {
				if (curMkl.Spec.Strategy.Priority != nil && mkl.Spec.Strategy.Priority == nil) || (curMkl.Spec.Strategy.Weighted != nil && mkl.Spec.Strategy.Weighted == nil) {
					return fmt.Errorf("invalid multikeylistener: %s - strategy cannot be changed", mkl.Name)
				}
			}
		}
	}
	return nil
}

func ValidateName(name string) error {
	if !rfc1123Regex.MatchString(name) {
		return fmt.Errorf("invalid name %q: %s", name, rfc1123Error)
	}
	return nil
}
