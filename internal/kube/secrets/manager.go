package secrets

import (
	corev1 "k8s.io/api/core/v1"
)

type SecretsCache interface {
	Get(key string) (*corev1.Secret, error)
	List() []*corev1.Secret
}

type SecretsCacheFactory func(stopCh <-chan struct{}, handler func(string, *corev1.Secret) error) SecretsCache
