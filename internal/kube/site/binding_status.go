package site

import skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"

type BindingStatus struct {
	connectors map[string][]string
	listeners  map[string][]string
}

func (s *BindingStatus) populate(network []skupperv2alpha1.SiteRecord) {
	for _, site := range network {
		for _, svc := range site.Services {
			s.connectors[svc.RoutingKey] = append(s.connectors[svc.RoutingKey], svc.Connectors...)
			s.listeners[svc.RoutingKey] = append(s.listeners[svc.RoutingKey], svc.Listeners...)
		}
	}
}
