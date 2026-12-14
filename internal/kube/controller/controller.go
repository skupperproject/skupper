package controller

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"regexp"
	"time"

	"github.com/skupperproject/skupper/internal/images"
	"github.com/skupperproject/skupper/internal/kube/certificates"
	internalclient "github.com/skupperproject/skupper/internal/kube/client"
	"github.com/skupperproject/skupper/internal/kube/grants"
	kubeqdr "github.com/skupperproject/skupper/internal/kube/qdr"
	"github.com/skupperproject/skupper/internal/kube/securedaccess"
	"github.com/skupperproject/skupper/internal/kube/site"
	"github.com/skupperproject/skupper/internal/kube/site/labels"
	"github.com/skupperproject/skupper/internal/kube/site/sizing"
	"github.com/skupperproject/skupper/internal/kube/watchers"
	"github.com/skupperproject/skupper/internal/version"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type Controller struct {
	self               skupperv2alpha1.Controller
	eventProcessor     *watchers.EventProcessor
	stopCh             <-chan struct{}
	siteScope          *site.Scope
	siteCaches         *site.ScopeCaches
	pods               podObservations
	startGrantServer   func()
	accessMgr          *securedaccess.SecuredAccessManager
	accessCaches       *securedaccess.ResourceCaches
	certificateWatcher *watchers.CertificateWatcher
	certMgr            *certificates.CertificateManagerImpl
	siteSizing         *sizing.Registry
	siteSizingWatcher  *watchers.ConfigMapWatcher
	labelling          *labels.LabelsAndAnnotations
	labellingWatcher   *watchers.ConfigMapWatcher
	namespaces         *NamespaceConfig
	log                *slog.Logger
	disableSecContext  bool
	configWriter       kubeqdr.ConfigMapWriter
}

func NewController(cli internalclient.Clients, config *Config, options ...watchers.EventProcessorCustomizer) (*Controller, error) {
	c := &Controller{
		eventProcessor: watchers.NewEventProcessor("Controller", cli, options...),
		siteSizing:     sizing.NewRegistry(), labelling: labels.NewLabelsAndAnnotations(config.Namespace),
		log:               slog.New(slog.Default().Handler()).With(slog.String("component", "kube.controller")),
		disableSecContext: config.DisableSecurityContext,
		configWriter:      kubeqdr.ConfigMapWriter{CompressionThreshold: config.RouterConfigCompressionThreshold},
	}
	hostname := os.Getenv("HOSTNAME")
	owner, err := c.getDeploymentForPod(hostname, config.Namespace)
	name := config.Name
	if err != nil {
		c.log.Info("Could not deduce owning deployment, some resources may need to be manually deleted when controller is deleted", slog.Any("error", err))
		if name == "" {
			name = hostname
			if name == "" {
				name = "skupper-controller"
			}
		}
	} else if name == "" {
		name = owner.Name
	}
	c.namespaces = newNamespaceConfig(config.Namespace+"/"+name, config.requireExplicitControl(), newControlLogging(config.WatchingAllNamespaces(), c.log))
	c.self = skupperv2alpha1.Controller{Name: name, Namespace: config.Namespace, Version: version.Version}
	c.certMgr = certificates.NewCertificateManager(c.eventProcessor)
	c.certMgr.SetControllerContext(c)
	c.accessMgr = securedaccess.NewSecuredAccessManager(c.eventProcessor, config.SecuredAccessConfig, c)
	c.siteScope = &site.Scope{Clients: cli, ConfigWriter: c.configWriter,
		Controlled: c.namespaces.observedIsControlled, Parameters: c.siteParameters, Controller: c.self}
	c.registerRouting(config)
	return c, nil
}

func (c *Controller) IsControlled(namespace string) bool { return c.namespaces.isControlled(namespace) }
func (c *Controller) Namespace() string                  { return c.self.Namespace }
func (c *Controller) SnapshotMetadata(namespace string) *labels.LabelsAndAnnotations {
	return c.labelling.Snapshot(namespace)
}

func (c *Controller) getDeploymentForPod(podName, namespace string) (*appsv1.Deployment, error) {
	matches := regexp.MustCompile(`^(\S+)\-[a-z0-9]+\-[a-z0-9]{5}$`).FindStringSubmatch(podName)
	if len(matches) != 2 {
		return nil, fmt.Errorf("Could not determine deployment name from %s", podName)
	}
	deployment, err := c.eventProcessor.GetKubeClient().AppsV1().Deployments(namespace).Get(context.TODO(), matches[1], metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("Failed to retrieve controller deployment for %s/%s: %s", namespace, matches[1], err)
	}
	return deployment, nil
}

func (c *Controller) Run(stopCh <-chan struct{}) error {
	if err := c.init(stopCh); err != nil {
		return err
	}
	return c.start(stopCh)
}

func (c *Controller) init(stopCh <-chan struct{}) error {
	started := time.Now()
	c.stopCh, c.siteScope.Stop = stopCh, stopCh
	go func() {
		<-stopCh
		c.stopPodWatches()
	}()
	c.eventProcessor.StartWatchers(stopCh)
	if !c.eventProcessor.WaitForCacheSync(stopCh) {
		return fmt.Errorf("Failed to wait for caches to sync")
	}
	c.namespaces.recover()
	if err := c.reconcilePodWatches(); err != nil {
		return err
	}
	if !c.syncInitialPods() {
		return fmt.Errorf("Failed to wait for Pod observations to sync")
	}
	for _, config := range c.siteSizingWatcher.List() {
		c.siteSizing.Update(config.Namespace+"/"+config.Name, config)
	}
	for _, config := range c.labellingWatcher.List() {
		c.labelling.Update(config.Namespace+"/"+config.Name, config)
	}
	c.eventProcessor.Enqueue(&c.pods, "")
	c.enqueueAllSites()
	if c.startGrantServer != nil {
		c.startGrantServer()
	}
	c.log.Info("Controller initialised", "version", c.self.Version, "duration", time.Since(started))
	return nil
}

func (c *Controller) start(stopCh <-chan struct{}) error {
	c.log.Info("Starting event loop")
	c.eventProcessor.Start(stopCh)
	<-stopCh
	c.eventProcessor.Stop()
	c.stopPodWatches()
	c.log.Info("Shutting down")
	return nil
}

func (c *Controller) siteParameters(namespace string) site.SnapshotParameters {
	sources := map[string]bool{}
	for _, attached := range c.siteCaches.Attached.List() {
		if attached.Spec.SiteNamespace == namespace {
			sources[attached.Namespace] = c.namespaces.observedIsControlled(attached.Namespace)
		}
	}
	accessTypes := map[string]bool{}
	for _, kind := range []string{"local", "loadbalancer", "nodeport", "route", "ingress", "ingress-nginx", "contour-http-proxy", "gateway"} {
		accessTypes[kind] = c.accessMgr.IsValidAccessType(kind)
	}
	return site.SnapshotParameters{SourcesControlled: sources, AccessTypes: accessTypes,
		Metadata: c.labelling, Sizing: c.siteSizing,
		RouterImage: images.GetRouterImageDetails(), AdaptorImage: images.GetKubeAdaptorImageDetails(),
		Version: version.Version, DisableSecurityContext: c.disableSecContext}
}

func (c *Controller) checkAccessToken(_ string, token *skupperv2alpha1.AccessToken) error {
	if token == nil || token.IsRedeemed() {
		return nil
	}
	observed, err := c.siteScope.ObserveSite(token.Namespace)
	if err != nil || observed == nil {
		return err
	}
	return grants.RedeemAccessToken(token.DeepCopy(), observed, c.eventProcessor)
}

func (c *Controller) generateLinkConfig(namespace, name, subject string, writer io.Writer) error {
	observed, err := c.siteScope.ObserveSite(namespace)
	if err != nil {
		return err
	}
	if observed == nil {
		return fmt.Errorf("Site not yet defined for %s", namespace)
	}
	generator, err := grants.NewTokenGenerator(observed, c.eventProcessor)
	if err != nil {
		return err
	}
	token, err := generator.NewCertToken(name, subject)
	if err != nil {
		return err
	}
	return token.Write(writer)
}
