package resources

import (
	"crypto/sha256"
	_ "embed"
	"fmt"
	"maps"
	"strconv"

	k8sresource "k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	skuppertypes "github.com/skupperproject/skupper/api/types"
	"github.com/skupperproject/skupper/internal/kube/resource"
	"github.com/skupperproject/skupper/internal/kube/site/sizing"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
)

//go:embed skupper-router-deployment.yaml
var routerDeploymentTemplate string

//go:embed skupper-router-local-service.yaml
var routerLocalServiceTemplate string

func resourceTemplates(site *skupperv2alpha1.Site, group string, size sizing.Sizing, disableSecCtx bool, routerImage, adaptorImage skuppertypes.ImageDetails) []resource.Template {
	templates := []resource.Template{
		{
			Name:       "deployment",
			Template:   routerDeploymentTemplate,
			Parameters: getCoreParams(site, group, size, disableSecCtx, routerImage, adaptorImage),
		},
		{
			Name:       "localService",
			Template:   routerLocalServiceTemplate,
			Parameters: getCoreParams(site, group, size, disableSecCtx, routerImage, adaptorImage),
		},
	}
	return templates
}

type CoreParams struct {
	SiteId             string
	SiteName           string
	Group              string
	Replicas           int
	ServiceAccount     string
	ConfigDigest       string
	RouterImage        skuppertypes.ImageDetails
	AdaptorImage       skuppertypes.ImageDetails
	Sizing             sizing.Sizing
	EnableAntiAffinity bool
	DisableSecCtx      bool
}

func configDigest(config *skupperv2alpha1.SiteSpec) string {
	if config != nil {
		// add any values from spec which require a router restart if changed:
		h := sha256.New()
		if config.Edge {
			h.Write([]byte("edge"))
		} else {
			h.Write([]byte("interior"))
		}
		if dcc := config.GetRouterDataConnectionCount(); dcc != "" {
			h.Write([]byte(dcc))
		}
		return fmt.Sprintf("%x", h.Sum(nil))
	}
	return ""
}

func getCoreParams(site *skupperv2alpha1.Site, group string, size sizing.Sizing, disableSecCtx bool, routerImage, adaptorImage skuppertypes.ImageDetails) *CoreParams {
	return &CoreParams{
		SiteId:             site.GetSiteId(),
		SiteName:           site.Name,
		Group:              group,
		Replicas:           1,
		ServiceAccount:     site.Spec.GetServiceAccount(),
		ConfigDigest:       configDigest(&site.Spec),
		RouterImage:        routerImage,
		AdaptorImage:       adaptorImage,
		Sizing:             size,
		EnableAntiAffinity: enableAntiAffinity(site),
		DisableSecCtx:      disableSecCtx,
	}
}

// Derive renders Kubernetes infrastructure from Site settings and policy.
func Derive(site *skupperv2alpha1.Site, group string, size sizing.Sizing, disableSecCtx bool, routerImage, adaptorImage skuppertypes.ImageDetails) ([]*unstructured.Unstructured, error) {
	// Match API quantity formatting so equivalent values such as 0.6 and 600m share receipts.
	for _, resources := range []*sizing.ContainerResources{&size.Router, &size.Adaptor} {
		resources.Requests, resources.Limits = maps.Clone(resources.Requests), maps.Clone(resources.Limits)
		for _, values := range []map[string]string{resources.Requests, resources.Limits} {
			for key, value := range values {
				quantity, err := k8sresource.ParseQuantity(value)
				if err != nil {
					return nil, fmt.Errorf("invalid Site sizing %s: %w", key, err)
				}
				values[key] = quantity.String()
			}
		}
	}
	var result []*unstructured.Unstructured
	for _, template := range resourceTemplates(site, group, size, disableSecCtx, routerImage, adaptorImage) {
		object, err := template.Render()
		if err != nil {
			return nil, err
		}
		object.SetNamespace(site.Namespace)
		result = append(result, object)
	}
	return result, nil
}

func enableAntiAffinity(site *skupperv2alpha1.Site) bool {
	return site.Spec.HA && !getValueAsBool(site.Spec.Settings, "disable-anti-affinity")
}

func getValueAsBool(settings map[string]string, key string) bool {
	if settings == nil {
		return false
	}
	if sval, ok := settings[key]; ok {
		bval, _ := strconv.ParseBool(sval)
		return bval
	}
	return false
}
