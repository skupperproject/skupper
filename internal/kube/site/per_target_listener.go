package site

import (
	"strings"

	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
)

func findTargetsInNetwork(prefix string, network []skupperv2alpha1.SiteRecord) []string {
	var results []string
	for _, site := range network {
		for _, service := range site.Services {
			if strings.HasPrefix(service.RoutingKey, prefix) && len(service.Connectors) > 0 {
				results = append(results, strings.TrimPrefix(service.RoutingKey, prefix))
			}
		}
	}
	return results
}
