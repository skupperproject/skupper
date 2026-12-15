package grants

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/ioutil"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"gotest.tools/v3/assert"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	internalclient "github.com/skupperproject/skupper/internal/kube/client"
	"github.com/skupperproject/skupper/internal/kube/client/fake"
	"github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
)

func Test_postTokenRequest(t *testing.T) {
	var tests = []struct {
		name              string
		token             *v2alpha1.AccessToken
		site              *v2alpha1.Site
		code              int
		body              string
		err               string
		expectedError     string
		exactError        string
		unexpectedInError string
		expectLoggedBody  bool
	}{
		{
			name:  "simple",
			token: tf.token("my-token", "x", "https://foo/xyz", "mycode", ""),
			site:  tf.site("my-site", "x"),
			code:  200,
			body:  "OK",
		},
		{
			name:              "not found unallowlisted",
			token:             tf.token("my-token", "x", "https://foo/xyz", "mycode", ""),
			site:              tf.site("my-site", "x"),
			code:              404,
			body:              "no such grant",
			exactError:        "Controller got failed response: 404 (Not Found)",
			unexpectedInError: "no such grant",
			expectLoggedBody:  true,
		},
		{
			name:             "not found allowlisted",
			token:            tf.token("my-token", "x", "https://foo/xyz", "mycode", ""),
			site:             tf.site("my-site", "x"),
			code:             404,
			body:             "No such claim\n",
			exactError:       "Controller got failed response: 404 (Not Found) No such claim",
			expectLoggedBody: true,
		},
		{
			name:             "forbidden allowlisted",
			token:            tf.token("my-token", "x", "https://foo/xyz", "mycode", ""),
			site:             tf.site("my-site", "x"),
			code:             403,
			body:             "Redemption of access token refused",
			exactError:       "Controller got failed response: 403 (Forbidden) Redemption of access token refused",
			expectLoggedBody: true,
		},
		{
			name:              "arbitrary error body hidden",
			token:             tf.token("my-token", "x", "https://foo/xyz", "mycode", ""),
			site:              tf.site("my-site", "x"),
			code:              502,
			body:              "<html><body>sensitive proxy error</body></html>",
			exactError:        "Controller got failed response: 502 (Bad Gateway)",
			unexpectedInError: "sensitive proxy error",
			expectLoggedBody:  true,
		},
		{
			name:          "bad url",
			token:         tf.token("my-token", "x", "foo://a:b", "mycode", ""),
			site:          tf.site("my-site", "x"),
			expectedError: "foo://a:b",
		},
		{
			name:          "bad url",
			token:         tf.token("my-token", "x", "https://foo", "mycode", ""),
			site:          tf.site("my-site", "x"),
			err:           "some kind of failure",
			expectedError: "some kind of failure",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var logBuf bytes.Buffer
			origLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, nil)))
			defer slog.SetDefault(origLogger)

			reader, err := postTokenRequest(tt.token, tt.site, tripper(tt.code, tt.body, tt.err))
			if tt.exactError != "" {
				assert.Error(t, err, tt.exactError)
			} else if tt.expectedError != "" {
				assert.ErrorContains(t, err, tt.expectedError)
			} else if err != nil {
				t.Error(err)
			} else {
				body, _ := io.ReadAll(reader)
				assert.Equal(t, string(body), tt.body)
			}
			if tt.unexpectedInError != "" {
				assert.Assert(t, !strings.Contains(err.Error(), tt.unexpectedInError))
			}
			if tt.expectLoggedBody {
				logged := logBuf.String()
				assert.Assert(t, strings.Contains(logged, fmt.Sprintf("statusCode=%d", tt.code)))
				assert.Assert(t, strings.Contains(logged, strings.TrimSpace(tt.body)))
			}
		})
	}
}

func Test_allowedGrantErrorMessagesFitLimit(t *testing.T) {
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer slog.SetDefault(origLogger)

	token := tf.token("my-token", "x", "https://foo/xyz", "mycode", "")
	site := tf.site("my-site", "x")
	for key, msg := range allowedGrantErrorMessages {
		// http.Error appends a trailing newline to each response body.
		assert.Assert(t, len(key)+1 <= maxErrorBodyBytes, "allowlisted error %q (%d bytes + newline) exceeds maxErrorBodyBytes (%d)", key, len(key), maxErrorBodyBytes)
		assert.Equal(t, key, msg)
		_, err := postTokenRequest(token, site, tripper(http.StatusInternalServerError, msg+"\n", ""))
		assert.Error(t, err, fmt.Sprintf("Controller got failed response: 500 (Internal Server Error) %s", msg))
	}
}

type TestTripper struct {
	code int
	body string
	err  string
}

func tripper(code int, body string, err string) http.RoundTripper {
	return &TestTripper{
		code: code,
		body: body,
		err:  err,
	}
}

func (t *TestTripper) RoundTrip(request *http.Request) (*http.Response, error) {
	if t.err != "" {
		return nil, errors.New(t.err)
	}
	return &http.Response{
		StatusCode: t.code,
		Body:       ioutil.NopCloser(bytes.NewBufferString(t.body)),
		Header:     make(http.Header),
	}, nil
}

func Test_handleTokenResponse(t *testing.T) {
	myToken, err := tf.secret("my-token", "", "My Subject", nil)
	if err != nil {
		t.Error(err)
	}
	myToken1, err := tf.secret("my-token", "test", "Another Subject", nil)
	if err != nil {
		t.Error(err)
	}
	var tests = []struct {
		name                 string
		token                *v2alpha1.AccessToken
		site                 *v2alpha1.Site
		body                 *CertToken
		failReadAt           int
		expectedStatus       string
		expectStatusContains string
		expectedError        string
		expectedLinks        []string
		expectedCosts        []int
		expectedSecret       string
		extraK8sObjects      []runtime.Object
		extraSkupperObjects  []runtime.Object
	}{
		{
			name:  "simple",
			token: tf.token("my-token", "test", "http://foo/xyz", "mycode", ""),
			site:  tf.site("my-site", "test"),
			body: &CertToken{
				tlsCredentials: myToken,
				links: []*v2alpha1.Link{
					tf.link("my-token", "", []v2alpha1.Endpoint{
						{
							Host: "foo",
							Port: "1234",
						},
					}, "my-token"),
				},
			},
			expectedStatus: "OK",
			expectedLinks:  []string{"my-token"},
			expectedSecret: "my-token",
		},
		{
			name:           "no data",
			token:          tf.token("my-token", "test", "http://foo/xyz", "mycode", ""),
			site:           tf.site("my-site", "test"),
			expectedStatus: "Controller could not decode response",
		},
		{
			name:  "failed read",
			token: tf.token("my-token", "test", "http://foo/xyz", "mycode", ""),
			site:  tf.site("my-site", "test"),
			body: &CertToken{
				tlsCredentials: myToken,
				links: []*v2alpha1.Link{
					tf.link("my-token", "", []v2alpha1.Endpoint{
						{
							Host: "foo",
							Port: "1234",
						},
					}, "my-token"),
				},
			},
			failReadAt:     1025,
			expectedStatus: "Controller could not decode response",
		},
		{
			name:  "secret collision",
			token: tf.token("my-token", "test", "http://foo/xyz", "mycode", ""),
			site:  tf.site("my-site", "test"),
			body: &CertToken{
				tlsCredentials: myToken,
				links: []*v2alpha1.Link{
					tf.link("my-token", "", []v2alpha1.Endpoint{
						{
							Host: "foo",
							Port: "1234",
						},
					}, "my-token"),
				},
			},
			expectedStatus:  "Controller could not create received secret: secrets \"my-token\" already exists",
			extraK8sObjects: []runtime.Object{myToken1},
		},
		{
			name:  "link collision",
			token: tf.token("my-token", "test", "http://foo/xyz", "mycode", ""),
			site:  tf.site("my-site", "test"),
			body: &CertToken{
				tlsCredentials: myToken,
				links: []*v2alpha1.Link{
					tf.link("my-token", "", []v2alpha1.Endpoint{
						{
							Host: "foo",
							Port: "1234",
						},
					}, "my-token"),
				},
			},
			expectedStatus:      "Controller could not create received link: links.skupper.io \"my-token\" already exists",
			extraSkupperObjects: []runtime.Object{tf.link("my-token", "test", nil, "")},
		},
		{
			name:  "link cost",
			token: tf.addLinkCost(tf.token("my-token", "test", "http://foo/xyz", "mycode", ""), 10),
			site:  tf.site("my-site", "test"),
			body: &CertToken{
				tlsCredentials: myToken,
				links: []*v2alpha1.Link{
					tf.link("my-token", "", []v2alpha1.Endpoint{
						{
							Host: "foo",
							Port: "1234",
						},
					}, "my-token"),
				},
			},
			expectedStatus: "OK",
			expectedLinks:  []string{"my-token"},
			expectedCosts:  []int{10},
			expectedSecret: "my-token",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			skupperObjects := []runtime.Object{tt.site, tt.token}
			if tt.extraSkupperObjects != nil {
				skupperObjects = append(skupperObjects, tt.extraSkupperObjects...)
			}
			client, _ := fake.NewFakeClient("test", tt.extraK8sObjects, skupperObjects, "")
			var buffer bytes.Buffer
			if tt.body != nil {
				tt.body.Write(&buffer)
			}
			var reader io.Reader
			reader = &buffer
			if tt.failReadAt != 0 {
				reader = &FailingReader{
					reader: reader,
					fail:   tt.failReadAt,
				}
			}
			err := handleTokenResponse(reader, tt.token, tt.site, client)
			if tt.expectedError != "" {
				assert.ErrorContains(t, err, tt.expectedError)
			} else if err != nil {
				t.Error(err)
			} else {
				token, err := client.GetSkupperClient().SkupperV2alpha1().AccessTokens("test").Get(context.TODO(), tt.token.Name, metav1.GetOptions{})
				if err != nil {
					t.Error(err)
				} else {
					assert.Equal(t, token.Status.Message, tt.expectedStatus)
					if tt.expectedSecret != "" {
						secret, err := client.GetKubeClient().CoreV1().Secrets("test").Get(context.TODO(), tt.expectedSecret, metav1.GetOptions{})
						if err != nil {
							t.Error(err)
						}
						assert.Assert(t, secret.Data["tls.crt"] != nil)
					}
					for i, name := range tt.expectedLinks {
						link, err := client.GetSkupperClient().SkupperV2alpha1().Links("test").Get(context.TODO(), name, metav1.GetOptions{})
						if err != nil {
							t.Error(err)
						} else {
							assert.Assert(t, len(link.Spec.Endpoints) > 0)
							if len(tt.expectedCosts) > i {
								assert.Equal(t, link.Spec.Cost, tt.expectedCosts[i])
							}
						}
					}
				}
			}
		})
	}
}

func stringP(val string) *string {
	return &val
}

func Test_RedeemAccessToken(t *testing.T) {
	var tests = []struct {
		name           string
		scheme         string
		fakeCa         *string
		tokenName      string
		grantUID       string
		defaultIssuer  string
		generatorErr   error
		endpoints      []v2alpha1.Endpoint
		expectedError  string
		expectedStatus string
		expectedLinks  []string
		expectedSecret string
		expectRedeemed bool
	}{
		{
			name:      "simple",
			scheme:    "https",
			tokenName: "my-token",
			endpoints: []v2alpha1.Endpoint{
				{
					Name: "inter-router",
					Host: "my-link-host",
					Port: "1111",
				},
				{
					Name: "edge",
					Host: "my-link-host",
					Port: "2222",
				},
			},
			expectedStatus: "OK",
			expectRedeemed: true,
			expectedLinks:  []string{"my-token"},
			expectedSecret: "my-token",
		},
		{
			name:      "ha",
			scheme:    "https",
			tokenName: "my-token",
			endpoints: []v2alpha1.Endpoint{
				{
					Name:  "inter-router",
					Host:  "my-link-host-1",
					Port:  "1111",
					Group: "one",
				},
				{
					Name:  "edge",
					Host:  "my-link-host-1",
					Port:  "2222",
					Group: "one",
				},
				{
					Name:  "inter-router",
					Host:  "my-link-host-2",
					Port:  "1111",
					Group: "two",
				},
				{
					Name:  "edge",
					Host:  "my-link-host-2",
					Port:  "2222",
					Group: "two",
				},
			},
			expectedStatus: "OK",
			expectRedeemed: true,
			expectedLinks:  []string{"my-token-1", "my-token-2"},
			expectedSecret: "my-token",
		},
		{
			name:      "tls disabled",
			scheme:    "http",
			fakeCa:    stringP("fake-ca"),
			tokenName: "my-token",
			endpoints: []v2alpha1.Endpoint{
				{
					Name: "inter-router",
					Host: "my-link-host",
					Port: "1111",
				},
				{
					Name: "edge",
					Host: "my-link-host",
					Port: "2222",
				},
			},
			expectedStatus: "token url scheme must be https",
			expectRedeemed: false,
			expectedLinks:  []string{},
			expectedSecret: "",
		},
		{
			name:      "tls enabled without ca",
			scheme:    "https",
			tokenName: "my-token",
			fakeCa:    stringP(""),
			endpoints: []v2alpha1.Endpoint{
				{
					Name: "inter-router",
					Host: "my-link-host",
					Port: "1111",
				},
				{
					Name: "edge",
					Host: "my-link-host",
					Port: "2222",
				},
			},
			expectedStatus: "token does not have a CA",
			expectRedeemed: false,
			expectedLinks:  []string{},
			expectedSecret: "",
		},
		{
			name:           "not known",
			scheme:         "https",
			tokenName:      "my-token",
			grantUID:       "a40fbe84-f276-4755-bf22-5ba980ab1661",
			expectedStatus: "Controller got failed response: 404 (Not Found) No such claim",
			expectRedeemed: false,
		},
		{
			name:           "no resolved endpoints",
			scheme:         "https",
			tokenName:      "my-token",
			expectedStatus: "Controller got failed response: 500 (Internal Server Error) No valid endpoints found for site",
		},
		{
			name:           "bad default issuer",
			scheme:         "https",
			tokenName:      "my-token",
			defaultIssuer:  "i-dont-exist",
			expectedStatus: "Controller got failed response: 500 (Internal Server Error) Could not get issuer for requested certificate",
		},
		{
			name:           "unallowlisted server error",
			scheme:         "https",
			tokenName:      "my-token",
			generatorErr:   errors.New("unexpected internal secret error"),
			expectedStatus: "Controller got failed response: 500 (Internal Server Error)",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			siteCa, err := tf.secret("skupper-site-ca", "test", "Test Site CA", nil)
			if err != nil {
				t.Error(err)
			}
			client, err := fake.NewFakeClient("test", []runtime.Object{siteCa}, []runtime.Object{tf.site("my-site", "test"), tf.grant("my-grant", "test", "")}, "")
			site, err := client.GetSkupperClient().SkupperV2alpha1().Sites("test").Get(context.TODO(), "my-site", metav1.GetOptions{})
			if err != nil {
				t.Error(err)
			}
			if tt.defaultIssuer != "" {
				site.Status.DefaultIssuer = tt.defaultIssuer
			} else {
				site.Status.DefaultIssuer = "skupper-site-ca"
			}
			site.Status.Endpoints = tt.endpoints
			site, err = client.GetSkupperClient().SkupperV2alpha1().Sites("test").UpdateStatus(context.TODO(), site, metav1.UpdateOptions{})
			if err != nil {
				t.Error(err)
			}

			grantGen := generator(site, client)
			if tt.generatorErr != nil {
				grantGen = func(namespace string, name string, subject string, writer io.Writer) error {
					return tt.generatorErr
				}
			}
			grants := newGrants(client, grantGen, tt.scheme, "")
			server := newServer(":0", tt.scheme == "https", grants)
			server.listen()
			grants.setUrl(fmt.Sprintf("localhost:%d", server.port()))
			myCreds, err := tf.secret("my-creds", "test", "grant server", []string{"localhost"})
			if err != nil {
				t.Error(err)
			}
			go server.serve()
			defer server.stop()
			if tt.scheme == "https" {
				secret := myCreds
				err = server.setCertificateFromSecret(secret)
				if err != nil {
					t.Error(err)
				}
				if grants.setCA(string(secret.Data["ca.crt"])) {
					grants.recheckCa()
				}
			}
			grant, err := client.GetSkupperClient().SkupperV2alpha1().AccessGrants("test").Get(context.TODO(), "my-grant", metav1.GetOptions{})
			if err != nil {
				t.Error(err)
			}
			err = grants.checkGrant(grant.Namespace+"/"+grant.Name, grant)
			if err != nil {
				t.Error(err)
			}

			token := tf.token(tt.tokenName, "test", grant.Status.Url, grant.Status.Code, grant.Status.Ca)
			if tt.grantUID != "" {
				token.Spec.Url = fmt.Sprintf("%s://localhost:%d/%s", tt.scheme, server.port(), tt.grantUID)
			}
			if tt.fakeCa != nil {
				token.Spec.Ca = *tt.fakeCa
			}
			token, err = client.GetSkupperClient().SkupperV2alpha1().AccessTokens("test").Create(context.TODO(), token, metav1.CreateOptions{})
			if err != nil {
				t.Error(err)
			}
			err = RedeemAccessToken(token, site, client)
			if tt.expectedError != "" {
				assert.ErrorContains(t, err, tt.expectedError)
			} else if err != nil {
				t.Error(err)
			} else {
				// verify the access token status is redeemed
				token, err = client.GetSkupperClient().SkupperV2alpha1().AccessTokens("test").Get(context.TODO(), tt.tokenName, metav1.GetOptions{})
				if err != nil {
					t.Error(err)
				} else {
					assert.Equal(t, token.Status.Message, tt.expectedStatus)
					redeemedCond := meta.FindStatusCondition(token.Status.Conditions, v2alpha1.CONDITION_TYPE_REDEEMED)
					assert.Assert(t, redeemedCond != nil)
					assert.Equal(t, redeemedCond.Message, tt.expectedStatus)
					if tt.expectRedeemed {
						assert.Assert(t, meta.IsStatusConditionTrue(token.Status.Conditions, v2alpha1.CONDITION_TYPE_REDEEMED))
						// verify we have link(s) and secret as expected
						for _, name := range tt.expectedLinks {
							link, err := client.GetSkupperClient().SkupperV2alpha1().Links("test").Get(context.TODO(), name, metav1.GetOptions{})
							if err != nil {
								t.Error(err)
							} else {
								assert.Assert(t, len(link.Spec.Endpoints) > 0)
							}
						}
						secret, err := client.GetKubeClient().CoreV1().Secrets("test").Get(context.TODO(), tt.expectedSecret, metav1.GetOptions{})
						if err != nil {
							t.Error(err)
						}
						assert.Assert(t, secret.Data["tls.crt"] != nil)
					} else {
						links, err := client.GetSkupperClient().SkupperV2alpha1().Links("test").List(context.TODO(), metav1.ListOptions{})
						if err != nil {
							t.Error(err)
						} else if len(links.Items) > 0 {
							t.Error("Expected no links")
						}
					}
				}
			}
		})
	}
}

type TestTokenGenerator struct {
	site    *v2alpha1.Site
	clients internalclient.Clients
}

func (g *TestTokenGenerator) generate(namespace string, name string, subject string, writer io.Writer) error {
	generator, err := NewTokenGenerator(g.site, g.clients)
	if err != nil {
		return err
	}
	token, err := generator.NewCertToken(name, subject)
	if err != nil {
		return err
	}
	return token.Write(writer)
}

func newTestTokenGenerator(site *v2alpha1.Site, clients internalclient.Clients) *TestTokenGenerator {
	return &TestTokenGenerator{
		site:    site,
		clients: clients,
	}
}

func generator(site *v2alpha1.Site, clients internalclient.Clients) GrantResponse {
	return newTestTokenGenerator(site, clients).generate
}

func Test_updateAccessTokenStatus(t *testing.T) {
	var tests = []struct {
		name           string
		errs           []error
		expectedStatus string
	}{
		{
			name:           "simple",
			errs:           []error{nil},
			expectedStatus: "OK",
		},
		{
			name:           "failure",
			errs:           []error{errors.New("something bad happened")},
			expectedStatus: "something bad happened",
		},
		{
			name:           "repeated failure",
			errs:           []error{errors.New("something bad happened"), errors.New("it happened again"), errors.New("it happened again")},
			expectedStatus: "it happened again",
		},
		{
			name:           "recovered sequence",
			errs:           []error{errors.New("something bad happened"), nil, nil},
			expectedStatus: "OK",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, _ := fake.NewFakeClient("test", nil, []runtime.Object{tf.token("my-token", "test", "", "", "")}, "")
			for _, err := range tt.errs {
				token, apiError := client.GetSkupperClient().SkupperV2alpha1().AccessTokens("test").Get(context.TODO(), "my-token", metav1.GetOptions{})
				if apiError != nil {
					t.Error(apiError)
				} else {
					updateAccessTokenStatus(token, err, client)
				}
			}
			token, apiError := client.GetSkupperClient().SkupperV2alpha1().AccessTokens("test").Get(context.TODO(), "my-token", metav1.GetOptions{})
			if apiError != nil {
				t.Error(apiError)
			} else {
				assert.Equal(t, token.Status.Message, tt.expectedStatus)
			}
		})
	}
}
