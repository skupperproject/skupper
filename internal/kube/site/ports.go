package site

import (
	"cmp"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/skupperproject/skupper/internal/ports"
	"github.com/skupperproject/skupper/internal/qdr"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

type Port struct {
	Name       string
	Port       int
	TargetPort int
	Protocol   corev1.Protocol
}

type ExposedPortSet struct {
	Host  string
	Ports map[string]Port
}

type ExposedPorts map[string]*ExposedPortSet

func (p ExposedPorts) Expose(host string, port Port) {
	if p[host] == nil {
		p[host] = &ExposedPortSet{Host: host, Ports: map[string]Port{}}
	}
	p[host].Ports[port.Name] = port
}

func toServicePorts(desired map[string]Port) map[string]corev1.ServicePort {
	results := map[string]corev1.ServicePort{}
	for name, details := range desired {
		results[name] = corev1.ServicePort{
			Name:       name,
			Port:       int32(details.Port),
			TargetPort: intstr.IntOrString{IntVal: int32(details.TargetPort)},
			Protocol:   details.Protocol,
		}
	}
	return results
}

// A published port retains its incumbent while the listener still claims it.
// New claimants compete only for unclaimed ports.
type publishedPortClaims map[string]string

func recoverPublishedPortClaims(s Snapshot, d *RoutingDesired, observed map[string]*qdr.RouterConfig, listeners []*skupperv2alpha1.Listener, multikey []*skupperv2alpha1.MultiKeyListener) publishedPortClaims {
	leaders := publishedPortClaims{}
	durableListeners := map[string]bool{}
	for _, config := range observed {
		for endpoint := range config.Bridges.TcpListeners {
			name, _, _ := strings.Cut(endpoint, "@")
			durableListeners[name] = true
		}
	}
	legacyTargets := map[string]string{}
	if config := observed["skupper-router"]; config != nil {
		for name, endpoint := range config.Bridges.TcpListeners {
			legacyTargets[endpoint.Port] = name
		}
	}
	recoverPortClaim := func(kind, name, portName, host string, port int, protocol corev1.Protocol) {
		claim := kind + " " + name
		key := host + "/" + strconv.Itoa(port)
		prefix := qdr.TcpListenerNamePrefix + name
		if kind == "MultiKeyListener" {
			prefix = "multiAddress/" + name
		}
		service := s.Services[host]
		if service == nil {
			if _, claimed := leaders[key]; !claimed && durableListeners[prefix] {
				leaders[key] = claim
			}
			return
		}
		if !ownedBySite(service, d.Site) {
			return
		}
		if owner := service.Annotations[listenerClaimAnnotationPrefix+strconv.Itoa(port)]; owner != "" {
			if _, claimed := leaders[key]; !claimed && owner == claim {
				leaders[key] = claim
			}
			return
		}
		for _, published := range service.Spec.Ports {
			if published.Name == portName && published.Port == int32(port) && published.Protocol == protocol {
				// Legacy names can alias across kinds. A published router target
				// disambiguates them until the Service gains an explicit claim.
				if endpoint := legacyTargets[published.TargetPort.String()]; endpoint != "" && endpoint != prefix && !strings.HasPrefix(endpoint, prefix+"@") {
					continue
				}
				if _, exists := leaders[key]; !exists {
					leaders[key] = claim
				}
			}
		}
	}
	for _, listener := range listeners {
		recoverPortClaim("Listener", listener.Name, listener.Name, listener.Spec.Host, listener.Spec.Port, listener.Protocol())
		if listener.Spec.ExposePodsByName {
			for _, target := range findTargetsInNetwork(listener.Spec.RoutingKey+".", d.Network) {
				recoverPortClaim("Listener", listener.Name, listener.Name, target, listener.Spec.Port, listener.Protocol())
			}
		}
	}
	for _, listener := range multikey {
		recoverPortClaim("MultiKeyListener", listener.Name, multiKeyListenerPortName(listener.Name), listener.Spec.Host, listener.Spec.Port, corev1.ProtocolTCP)
	}
	return leaders
}

func (p publishedPortClaims) conflict(claim, host string, port int) error {
	if leader, exists := p[host+"/"+strconv.Itoa(port)]; exists && leader != claim {
		return fmt.Errorf("%s with host %s and port %d already exists in namespace", leader, host, port)
	}
	return nil
}

func (p publishedPortClaims) claimServicePort(claim, host string, port int) error {
	if err := p.conflict(claim, host, port); err != nil {
		return err
	}
	p[host+"/"+strconv.Itoa(port)] = claim
	return nil
}

type routerPortAssignments struct {
	keys map[string]int
	pool *ports.FreePorts
}

func recoverAllocations(site *skupperv2alpha1.Site, version string, configs map[string]*qdr.RouterConfig) (*routerPortAssignments, error) {
	p := &routerPortAssignments{keys: map[string]int{}, pool: ports.NewFreePorts()}
	for _, listener := range initialRouterConfig(site, version).Listeners {
		p.pool.InUse(int(listener.Port))
	}
	names := slices.Sorted(maps.Keys(configs))
	slices.SortStableFunc(names, func(a, b string) int {
		if a == b {
			return 0
		}
		if a == "skupper-router" {
			return -1
		}
		if b == "skupper-router" {
			return 1
		}
		return cmp.Compare(a, b)
	})
	// Canonical primary wins differing group observations; all observed ports
	// remain reserved until the corresponding durable configs have converged.
	used := map[int]string{}
	for _, name := range names {
		config := configs[name]
		for _, listener := range config.Listeners {
			p.pool.InUse(int(listener.Port))
		}
		for _, name := range slices.Sorted(maps.Keys(config.Bridges.TcpListeners)) {
			listener := config.Bridges.TcpListeners[name]
			port, err := strconv.Atoi(listener.Port)
			if err != nil || port < 1 || port > 65535 {
				return nil, fmt.Errorf("invalid durable listener port %q", listener.Port)
			}
			p.pool.InUse(port)
			key := qdr.PortMappingKey(listener)
			if _, exists := p.keys[key]; exists {
				continue
			}
			if previous, exists := used[port]; exists && previous != key {
				return nil, fmt.Errorf("durable listener port %d has conflicting allocations", port)
			}
			p.keys[key], used[port] = port, key
		}
	}
	return p, nil
}

func (p *routerPortAssignments) get(key string) (int, error) {
	if port, ok := p.keys[key]; ok {
		return port, nil
	}
	port, err := p.pool.NextFreePort()
	if err == nil {
		p.keys[key] = port
	}
	return port, err
}
