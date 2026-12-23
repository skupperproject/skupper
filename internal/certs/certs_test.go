/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package certs

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestGenerateCASecret(t *testing.T) {
	name := "ca-secret"
	cn := "www.example.com"
	ca_secret, err := GenerateSecret(name, cn, nil, 0, nil)
	if err != nil {
		t.Error(err)
	}
	data, ok := ca_secret.Data["tls.crt"]
	if !ok {
		t.Error("Invalid secret, tls.crt is missing")
	}
	cert, err := DecodeCertificate(data)

	if err != nil {
		t.Error("Error decoding certificate")
	}

	assert.Equal(t, 0, len(cert.DNSNames))
	assert.Equal(t, cn, cert.Issuer.CommonName)
	assert.Equal(t, cert.IsCA, true)
	assert.Equal(t, name, ca_secret.Name)
}

func TestGenerateSecret(t *testing.T) {
	ca_cn := "www.example.com"
	ca_secret, err := GenerateSecret("test-secret", ca_cn, []string{"134.565.56.77"}, 0, nil)
	if err != nil {
		t.Error(err)
	}
	my_secret_cn := "www.my.example.com"
	my_secret_host := "172.565.56.77"
	my_secret, err := GenerateSecret("my_secret", my_secret_cn, []string{my_secret_host}, 86400000000000 /*duration of 1 day*/, ca_secret)
	if err != nil {
		t.Error(err)
	}
	data, ok := my_secret.Data["tls.crt"]
	if !ok {
		t.Error("Invalid secret, tls.crt is missing")
	}
	my_cert, err := DecodeCertificate(data)
	if err != nil {
		t.Error("Error decoding certificate")
	}

	assert.Equal(t, my_secret_cn, my_cert.Subject.CommonName)
	assert.Equal(t, ca_cn, my_cert.Issuer.CommonName)

	// Instantiate the Secret object.
	caSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "emptyCASecret",
			Namespace: "testNamespace",
		},
		//  To create a 0-byte data field, initialize the map as empty.
		//  The type is map[string][]byte.
		Data: map[string][]byte{},
		Type: corev1.SecretTypeOpaque,
	}

	for _, tc := range []struct {
		name string
		data map[string][]byte
	}{
		{name: "empty map", data: map[string][]byte{}},
		{name: "nil data", data: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caSecret.Data = tc.data
			result, err := GenerateSecret("test-secret", ca_cn, nil, 0, caSecret)
			assert.ErrorContains(t, err, `Secret "emptyCASecret"`)
			assert.Assert(t, result == nil)
		})
	}
}

// TestGH2284 exercises the ability to generate and parse x509 certificates
// with invalid empty DNS names.
//
// Prior to Skupper version 2.1.2 bug GH2277 resulted in the creation of many
// such certificates for CA and client use. A Go1.24.8 (and Go1.25.2) security
// fix briefly enabled strict validation that prevented the parsing of these
// certificates. These strict validations were relaxed in a subsequent point
// release.
func TestGH2284(t *testing.T) {
	invalidDNSHosts := []string{""}
	secret, err := GenerateSecret("issue-2284", "local.test", invalidDNSHosts, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	certBytes, ok := secret.Data["tls.crt"]
	if !ok {
		t.Fatal("Invalid secret, tls.crt is missing")
	}
	cert, err := DecodeCertificate(certBytes)

	const errMsgSANdNS = `x509: SAN dNSName is malformed`
	if err != nil {
		if err.Error() == errMsgSANdNS {
			t.Fatalf("Unexpected error %q: see https://github.com/skupperproject/skupper/issues/2284", err)
		}
		t.Fatalf("Unexpected error decoding certificate: %q", err)
	}

	assert.DeepEqual(t, cert.DNSNames, []string{""})
}

func TestGenerateSecretWithImportedCA(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	assert.NilError(t, err)
	p256Key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	assert.NilError(t, err)
	p384Key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	assert.NilError(t, err)

	for _, tc := range []struct {
		name, pemType string
		key           crypto.Signer
		signature     x509.SignatureAlgorithm
	}{
		{"RSA/PKCS1", "RSA PRIVATE KEY", rsaKey, x509.SHA256WithRSA},
		{"RSA/PKCS8", "PRIVATE KEY", rsaKey, x509.SHA256WithRSA},
		{"P256/SEC1", "EC PRIVATE KEY", p256Key, x509.ECDSAWithSHA256},
		{"P256/PKCS8", "PRIVATE KEY", p256Key, x509.ECDSAWithSHA256},
		{"P384/SEC1", "EC PRIVATE KEY", p384Key, x509.ECDSAWithSHA384},
		{"P384/PKCS8", "PRIVATE KEY", p384Key, x509.ECDSAWithSHA384},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var keyDER []byte
			switch tc.pemType {
			case "RSA PRIVATE KEY":
				keyDER = x509.MarshalPKCS1PrivateKey(rsaKey)
			case "EC PRIVATE KEY":
				keyDER, err = x509.MarshalECPrivateKey(tc.key.(*ecdsa.PrivateKey))
			default:
				keyDER, err = x509.MarshalPKCS8PrivateKey(tc.key)
			}
			assert.NilError(t, err)

			now := time.Now()
			template := &x509.Certificate{
				SerialNumber:          big.NewInt(1),
				Subject:               pkix.Name{CommonName: "imported CA"},
				NotBefore:             now.Add(-time.Minute),
				NotAfter:              now.Add(2 * time.Hour),
				IsCA:                  true,
				BasicConstraintsValid: true,
				KeyUsage:              x509.KeyUsageCertSign,
			}
			caDER, err := x509.CreateCertificate(rand.Reader, template, template, tc.key.Public(), tc.key)
			assert.NilError(t, err)
			caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
			keyPEM := pem.EncodeToMemory(&pem.Block{Type: tc.pemType, Bytes: keyDER})
			ca := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "imported-ca"},
				Type:       corev1.SecretTypeTLS,
				Data: map[string][]byte{
					"tls.crt": append(append([]byte{}, caPEM...), keyPEM...),
					"tls.key": keyPEM,
				},
			}

			leaf, err := GenerateSecret("leaf", "router", []string{"router.example.net"}, time.Hour, ca)
			assert.NilError(t, err)
			pair, err := tls.X509KeyPair(leaf.Data["tls.crt"], leaf.Data["tls.key"])
			assert.NilError(t, err)
			cert, err := x509.ParseCertificate(pair.Certificate[0])
			assert.NilError(t, err)
			assert.Equal(t, cert.SignatureAlgorithm, tc.signature)
			assert.Equal(t, cert.PublicKeyAlgorithm, x509.RSA)
			assert.Equal(t, cert.PublicKey.(*rsa.PublicKey).Size(), 256)
			assert.Equal(t, cert.KeyUsage, x509.KeyUsageDigitalSignature|x509.KeyUsageKeyEncipherment)
			keyBlock, _ := pem.Decode(leaf.Data["tls.key"])
			assert.Equal(t, keyBlock.Type, "RSA PRIVATE KEY")
			assert.DeepEqual(t, leaf.Data["ca.crt"], caPEM)
			roots := x509.NewCertPool()
			assert.Assert(t, roots.AppendCertsFromPEM(leaf.Data["ca.crt"]))
			_, err = cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: "router.example.net"})
			assert.NilError(t, err)
			_, err = cert.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
			assert.NilError(t, err)

			ca.Data["tls.key"] = pem.EncodeToMemory(&pem.Block{Type: "TEST DATA", Bytes: keyDER})
			_, err = GenerateSecret("leaf", "router", nil, time.Hour, ca)
			assert.ErrorContains(t, err, `Secret "imported-ca"`)
			assert.ErrorContains(t, err, "failed to find PEM block")

			wrongKey := crypto.Signer(p384Key)
			if tc.key == p384Key {
				wrongKey = p256Key
			}
			wrongDER, err := x509.MarshalPKCS8PrivateKey(wrongKey)
			assert.NilError(t, err)
			ca.Data["tls.key"] = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: wrongDER})
			_, err = GenerateSecret("leaf", "router", nil, time.Hour, ca)
			assert.ErrorContains(t, err, `Secret "imported-ca"`)
			assert.ErrorContains(t, err, "does not match")
		})
	}
}
