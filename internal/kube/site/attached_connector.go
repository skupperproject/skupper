package site

import (
	skupperv2alpha1 "github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func attachedConnectorAsConnector(definition *skupperv2alpha1.AttachedConnector, binding *skupperv2alpha1.AttachedConnectorBinding) *skupperv2alpha1.Connector {
	return &skupperv2alpha1.Connector{
		ObjectMeta: metav1.ObjectMeta{
			Name: definition.Name,
		},
		Spec: skupperv2alpha1.ConnectorSpec{
			RoutingKey:     binding.Spec.RoutingKey,
			Type:           definition.Spec.Type,
			Port:           definition.Spec.Port,
			TlsCredentials: definition.Spec.TlsCredentials,
			UseClientCert:  definition.Spec.UseClientCert,
		},
	}
}
