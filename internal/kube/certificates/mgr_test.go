package certificates

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skupperproject/skupper/internal/certs"

	"github.com/skupperproject/skupper/internal/kube/site/labels"
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type FakeContext struct {
	controlled  map[string]bool
	labels      map[string]string
	annotations map[string]string
}

func secret(name string, namespace string, data map[string][]byte, labels map[string]string, annotations map[string]string) *corev1.Secret {
	return &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "Secret",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Data: data,
	}
}

// managedWithOwnerHosts sets up a Certificate with skupper controlled and owner hosts annotations
func managedWithOwnerHosts(t *testing.T, cert *skupperv2alpha1.Certificate, ref metav1.OwnerReference, hosts ...string) *skupperv2alpha1.Certificate {
	t.Helper()
	cert.ObjectMeta.OwnerReferences = append(cert.ObjectMeta.OwnerReferences, ref)
	specHosts := make(map[string]struct{}, len(cert.Spec.Hosts))
	for _, specHost := range cert.Spec.Hosts {
		specHosts[specHost] = struct{}{}
	}
	for _, host := range hosts {
		if _, ok := specHosts[host]; ok {
			continue
		}
		cert.Spec.Hosts = append(cert.Spec.Hosts, host)
	}
	setAnnotation(&cert.ObjectMeta, annotationKeySkupperControlled, "")
	setAnnotation(
		&cert.ObjectMeta,
		certificateHostsAnnotationKey(string(ref.UID)),
		strings.Join(hosts, ","),
	)
	return cert
}

func certificate(name string, namespace string, ca string, subject string, hosts []string, client bool, server bool, labels map[string]string, annotations map[string]string) *skupperv2alpha1.Certificate {
	return &skupperv2alpha1.Certificate{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "skupper.io/v2alpha1",
			Kind:       "Certificate",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: skupperv2alpha1.CertificateSpec{
			Ca:      ca,
			Subject: subject,
			Hosts:   hosts,
			Client:  client,
			Server:  server,
			Signing: false,
		},
	}
}

func caCertificate(name string, namespace string, subject string, labels map[string]string, annotations map[string]string) *skupperv2alpha1.Certificate {
	return &skupperv2alpha1.Certificate{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "skupper.io/v2alpha1",
			Kind:       "Certificate",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: skupperv2alpha1.CertificateSpec{
			Subject: subject,
			Signing: true,
		},
	}
}

func fakeContext() *FakeContext {
	return &FakeContext{
		controlled:  map[string]bool{},
		labels:      map[string]string{},
		annotations: map[string]string{},
	}
}

func (c *FakeContext) control(namespace string) *FakeContext {
	c.controlled[namespace] = true
	return c
}

func (c *FakeContext) label(key, value string) *FakeContext {
	c.labels[key] = value
	return c
}

func (c *FakeContext) annotate(key, value string) *FakeContext {
	c.annotations[key] = value
	return c
}

func (c *FakeContext) IsControlled(namespace string) bool {
	return c.controlled[namespace]
}

func (c *FakeContext) SnapshotMetadata(namespace string) *labels.LabelsAndAnnotations {
	policy := labels.NewLabelsAndAnnotations(namespace)
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "test-policy", Labels: map[string]string{"skupper.io/label-template": "true"}, Annotations: c.annotations}}
	for k, v := range c.labels {
		cm.Labels[k] = v
	}
	_ = policy.Update(namespace+"/test-policy", cm)
	return policy.Snapshot(namespace)
}

var fixtureCAs = struct {
	sync.Mutex
	byName map[string]*corev1.Secret
}{byName: map[string]*corev1.Secret{}}

// fixtureCASecret returns a copy of a CA generated once per name for the
// package.
func fixtureCASecret(t *testing.T, name, namespace string) *corev1.Secret {
	t.Helper()
	fixtureCAs.Lock()
	defer fixtureCAs.Unlock()
	ca, ok := fixtureCAs.byName[name]
	if !ok {
		var err error
		ca, err = certs.GenerateSecret(name, "skupper test CA", nil, time.Hour*8, nil)
		assert.NilError(t, err)
		fixtureCAs.byName[name] = ca
	}
	secret := ca.DeepCopy()
	secret.Namespace = namespace
	return secret
}
