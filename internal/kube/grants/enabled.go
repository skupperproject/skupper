package grants

import (
	"fmt"
	"log/slog"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/skupperproject/skupper/internal/kube/watchers"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	"k8s.io/client-go/tools/cache"
)

type NamespaceFilter func(string) bool

func enabled(controller *watchers.EventProcessor, currentNamespace string, watchNamespace string, config *GrantConfig, generator GrantResponse, filter NamespaceFilter, secrets *watchers.SecretWatcher) *GrantsEnabled {
	gc := &GrantsEnabled{
		grants:     newGrants(controller, generator, config.scheme(), config.BaseUrl),
		logger:     slog.New(slog.Default().Handler()).With(slog.String("component", "kube.grants.enabled")),
		filter:     filter,
		secretName: config.TlsCredentialsSecret,
	}
	gc.server = newServer(config.addr(), config.tlsEnabled(), gc.grants)

	gc.grantWatcher = controller.WatchAccessGrants(watchNamespace, watchers.FilterByNamespace(filter, gc.grants.checkGrant))
	gc.secretWatcher = controller.SubscribeSecrets(secrets, gc.secretName, gc.secretChanged)

	if config.AutoConfigure {
		ac, err := newAutoConfigure(gc.securedAccessChanged, controller, currentNamespace, config)
		if err != nil {
			gc.logger.Error("Auto configuration of grant server failed, will retry", slog.Any("error", err))
			go ac.retryConfigure(controller, currentNamespace, time.Second, time.Minute, gc.logger)
		}
		gc.autoConfigure = ac
	}
	if config.RedeemByKey {
		gc.grants.keyRedeem = true
	}
	return gc
}

type GrantsEnabled struct {
	grants        *Grants
	server        *Server
	grantWatcher  *watchers.AccessGrantWatcher
	secretWatcher *watchers.SecretWatcher
	secretName    string
	autoConfigure *AutoConfigure
	started       bool
	filter        NamespaceFilter
	logger        *slog.Logger
}

func (c *GrantsEnabled) Start() {
	c.recoverGrants()
	c.recoverSecrets()
	if c.autoConfigure == nil {
		c.server.start()
	}
}

func (c *GrantsEnabled) recoverGrants() {
	for _, grant := range c.grantWatcher.List() {
		if c.filter != nil && !c.filter(grant.Namespace) {
			continue
		}
		c.grants.checkGrant(fmt.Sprintf("%s/%s", grant.Namespace, grant.Name), grant)
	}
}

func (c *GrantsEnabled) recoverSecrets() {
	for _, secret := range c.secretWatcher.List() {
		c.secretChanged(fmt.Sprintf("%s/%s", secret.Namespace, secret.Name), secret)
	}
}

func (c *GrantsEnabled) secretChanged(key string, secret *corev1.Secret) error {
	namespace, name, err := cache.SplitMetaNamespaceKey(key)
	if err != nil {
		return err
	}
	if name != c.secretName || (c.filter != nil && !c.filter(namespace)) {
		return nil
	}
	return c.tlsCredentialsUpdated(key, secret)
}

func (s *GrantsEnabled) securedAccessChanged(key string, se *skupperv2alpha1.SecuredAccess) error {
	if se != nil && len(se.Status.Endpoints) > 0 {
		if s.grants.setUrl(se.Status.Endpoints[0].Url()) {
			s.grants.recheckUrl()
		}
		if !s.started {
			s.started = true
			s.logger.Info("Starting grant server")
			s.server.start()
		}
	}
	return nil
}

func (s *GrantsEnabled) tlsCredentialsUpdated(key string, secret *corev1.Secret) error {
	if secret == nil {
		return nil
	}
	if err := s.server.setCertificateFromSecret(secret); err != nil {
		s.logger.Info("Could not set certificate from grant server", slog.String("key", key), slog.Any("error", err))
		return nil
	}
	if s.grants.setCA(string(secret.Data["ca.crt"])) {
		s.grants.recheckCa()
	}
	return nil
}
