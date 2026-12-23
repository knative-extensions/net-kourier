/*
Copyright 2020 The Knative Authors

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

package generator

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	v3 "github.com/envoyproxy/go-control-plane/envoy/config/cluster/v3"
	envoycorev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	endpoint "github.com/envoyproxy/go-control-plane/envoy/config/endpoint/v3"
	route "github.com/envoyproxy/go-control-plane/envoy/config/route/v3"
	auth "github.com/envoyproxy/go-control-plane/envoy/extensions/transport_sockets/tls/v3"
	envoymatcherv3 "github.com/envoyproxy/go-control-plane/envoy/type/matcher/v3"
	"github.com/envoyproxy/go-control-plane/pkg/wellknown"
	"github.com/google/go-cmp/cmp"
	"google.golang.org/protobuf/testing/protocmp"
	"google.golang.org/protobuf/types/known/anypb"
	"gotest.tools/v3/assert"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	envoy "knative.dev/net-kourier/pkg/envoy/api"
	"knative.dev/net-kourier/pkg/reconciler/ingress/config"
	"knative.dev/networking/pkg/apis/networking"
	"knative.dev/networking/pkg/apis/networking/v1alpha1"
	"knative.dev/networking/pkg/certificates"
	netconfig "knative.dev/networking/pkg/config"
	pkgtest "knative.dev/pkg/reconciler/testing"
	"knative.dev/pkg/system"
)

func TestIngressTranslator(t *testing.T) {
	tests := []struct {
		name    string
		in      *v1alpha1.Ingress
		state   []runtime.Object
		want    *translatedIngress
		wantErr bool
	}{{
		name: "simple",
		in:   ing("simplens", "simplename"),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(simplens/simplename).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(simplens/simplename).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							"rewritten.example.com"),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "simplens",
					Name:      "simplename",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbEndpoints,
						false,
						nil,
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		name: "external-domain-tls",
		in: ing("testspace", "testname", func(ing *v1alpha1.Ingress) {
			ing.Spec.TLS = []v1alpha1.IngressTLS{{
				Hosts:           []string{"foo.example.com"},
				SecretNamespace: "secretns",
				SecretName:      "secretname",
			}}
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			secret,
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(testspace/testname).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							"rewritten.example.com"),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "testspace",
					Name:      "testname",
				},
				externalSNIMatches: []*envoy.SNIMatch{{
					Hosts: []string{"foo.example.com"},
					CertSource: types.NamespacedName{
						Namespace: "secretns",
						Name:      "secretname",
					},
					CertificateChain: secretCert,
					PrivateKey:       privateKey,
				}},
				localSNIMatches: []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbEndpoints,
						false,
						nil,
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: vHosts,
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		name: "cluster-local-domain-tls",
		in: ing("testspace", "testname", func(ing *v1alpha1.Ingress) {
			ing.Spec.TLS = []v1alpha1.IngressTLS{{
				Hosts:           []string{"foo.ns.svc.cluster.local", "foo.ns.svc", "foo.ns"},
				SecretNamespace: "secretns",
				SecretName:      "secretname",
			}}
			ing.Spec.Rules[0].Visibility = v1alpha1.IngressVisibilityClusterLocal
			ing.Spec.Rules[0].Hosts = []string{"foo.ns.svc.cluster.local", "foo.ns.svc", "foo.ns"}
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			secret,
		},
		want: func() *translatedIngress {
			testRoute := envoy.NewRoute(
				"(testspace/testname).Domain[foo.ns.svc.cluster.local].Paths[/test]",
				[]*route.HeaderMatcher{{
					Name: "testheader",
					HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
						StringMatch: &envoymatcherv3.StringMatcher{
							MatchPattern: &envoymatcherv3.StringMatcher_Exact{
								Exact: "foo",
							},
						},
					},
				}},
				"/test",
				[]*route.WeightedCluster_ClusterWeight{
					envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
				},
				0,
				map[string]string{"foo": "bar"},
				"rewritten.example.com")

			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.ns]",
					[]string{"foo.ns", "foo.ns:*"},
					[]*route.Route{testRoute},
				),
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.ns.svc]",
					[]string{"foo.ns.svc", "foo.ns.svc:*"},
					[]*route.Route{testRoute},
				),
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.ns.svc.cluster.local]",
					[]string{"foo.ns.svc.cluster.local", "foo.ns.svc.cluster.local:*"},
					[]*route.Route{testRoute},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "testspace",
					Name:      "testname",
				},
				localSNIMatches: []*envoy.SNIMatch{{
					Hosts: []string{"foo.ns.svc.cluster.local", "foo.ns.svc", "foo.ns"},
					CertSource: types.NamespacedName{
						Namespace: "secretns",
						Name:      "secretname",
					},
					CertificateChain: secretCert,
					PrivateKey:       privateKey,
				}},
				externalSNIMatches: []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbEndpoints,
						false,
						nil,
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    []*route.VirtualHost{},
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    vHosts,
			}
		}(),
	}, {
		name: "external-domain-tls redirect",
		in: ing("testspace", "testname", func(ing *v1alpha1.Ingress) {
			ing.Spec.TLS = []v1alpha1.IngressTLS{{
				Hosts:           []string{"foo.example.com"},
				SecretNamespace: "secretns",
				SecretName:      "secretname",
			}}
			ing.Spec.HTTPOption = v1alpha1.HTTPOptionRedirected
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			secret,
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(testspace/testname).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							"rewritten.example.com"),
					},
				),
			}
			vHostsRedirect := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRedirectRoute(
							"(testspace/testname).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test"),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "testspace",
					Name:      "testname",
				},
				externalSNIMatches: []*envoy.SNIMatch{{
					Hosts: []string{"foo.example.com"},
					CertSource: types.NamespacedName{
						Namespace: "secretns",
						Name:      "secretname",
					},
					CertificateChain: secretCert,
					PrivateKey:       privateKey,
				}},
				localSNIMatches: []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbEndpoints,
						false,
						nil,
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    vHostsRedirect,
				externalTLSVirtualHosts: vHosts,
				localVirtualHosts:       vHostsRedirect,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		// cluster-local-domain-tls is not affected by HTTPOption.
		name: "cluster-local-domain-tls redirect",
		in: ing("testspace", "testname", func(ing *v1alpha1.Ingress) {
			ing.Spec.TLS = []v1alpha1.IngressTLS{{
				Hosts:           []string{"foo.example.com"},
				SecretNamespace: "secretns",
				SecretName:      "secretname",
			}}
			ing.Spec.HTTPOption = v1alpha1.HTTPOptionRedirected
			ing.Spec.Rules[0].Visibility = v1alpha1.IngressVisibilityClusterLocal
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			secret,
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(testspace/testname).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							"rewritten.example.com"),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "testspace",
					Name:      "testname",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches: []*envoy.SNIMatch{{
					Hosts: []string{"foo.example.com"},
					CertSource: types.NamespacedName{
						Namespace: "secretns",
						Name:      "secretname",
					},
					CertificateChain: secretCert,
					PrivateKey:       privateKey,
				}},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbEndpoints,
						false,
						nil,
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    []*route.VirtualHost{},
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    vHosts,
			}
		}(),
	}, {
		name: "external-domain-tls invalid",
		in: ing("testspace", "testname", func(ing *v1alpha1.Ingress) {
			ing.Spec.TLS = []v1alpha1.IngressTLS{{
				Hosts:           []string{"foo.example.com"},
				SecretNamespace: "secretns",
				SecretName:      "secretname",
			}}
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			invalidSecret,
		},
		wantErr: true,
	}, {
		name: "cluster-local-domain-tls invalid",
		in: ing("testspace", "testname", func(ing *v1alpha1.Ingress) {
			ing.Spec.TLS = []v1alpha1.IngressTLS{{
				Hosts:           []string{"foo.example.com"},
				SecretNamespace: "secretns",
				SecretName:      "secretname",
			}}
			ing.Spec.Rules[0].Visibility = v1alpha1.IngressVisibilityClusterLocal
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			invalidSecret,
		},
		wantErr: true,
	}, {
		name: "split",
		in: ing("testspace", "testname", func(ing *v1alpha1.Ingress) {
			path := &ing.Spec.Rules[0].HTTP.Paths[0]
			path.Splits[0].Percent = 33
			path.Splits = append(path.Splits, v1alpha1.IngressBackendSplit{
				Percent: 33,
				IngressBackend: v1alpha1.IngressBackend{
					ServiceNamespace: "servicens2",
					ServiceName:      "servicename2",
					ServicePort:      intstr.FromString("http"),
				},
			}, v1alpha1.IngressBackendSplit{
				Percent: 34,
				IngressBackend: v1alpha1.IngressBackend{
					ServiceNamespace: "servicens3",
					ServiceName:      "servicename3",
					ServicePort:      intstr.FromString("http"),
				},
			})
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			svc("servicens2", "servicename2"),
			eps("servicens2", "servicename2"),
			svc("servicens3", "servicename3", func(svc *corev1.Service) {
				svc.Spec.Type = corev1.ServiceTypeExternalName
				svc.Spec.ExternalName = "example.com"
			}),
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(testspace/testname).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 33, map[string]string{"baz": "gna"}),
								envoy.NewWeightedCluster("servicens2/servicename2", 33, nil),
								envoy.NewWeightedCluster("servicens3/servicename3", 34, nil),
							},
							0,
							map[string]string{"foo": "bar"},
							"rewritten.example.com"),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "testspace",
					Name:      "testname",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbEndpoints,
						false,
						nil,
						v3.Cluster_STATIC,
					),
					envoy.NewCluster(
						"servicens2/servicename2",
						5*time.Second,
						lbEndpoints,
						false,
						nil,
						v3.Cluster_STATIC,
					),
					envoy.NewCluster(
						"servicens3/servicename3",
						5*time.Second,
						[]*endpoint.LbEndpoint{envoy.NewLBEndpoint("example.com", 80)},
						false,
						nil,
						v3.Cluster_LOGICAL_DNS,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		name: "path defaulting",
		in: ing("testspace", "testname", func(ing *v1alpha1.Ingress) {
			ing.Spec.Rules[0].HTTP.Paths[0].Path = ""
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(testspace/testname).Domain[foo.example.com].Paths[/]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							"rewritten.example.com"),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "testspace",
					Name:      "testname",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbEndpoints,
						false,
						nil,
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		name: "external service",
		in:   ing("testspace", "testname"),
		state: []runtime.Object{
			svc("servicens", "servicename", func(svc *corev1.Service) {
				svc.Spec.Type = corev1.ServiceTypeExternalName
				svc.Spec.ExternalName = "example.com"
			}),
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(testspace/testname).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							"rewritten.example.com"),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "testspace",
					Name:      "testname",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						[]*endpoint.LbEndpoint{envoy.NewLBEndpoint("example.com", 80)},
						false,
						nil,
						v3.Cluster_LOGICAL_DNS,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		name: "external service without service port",
		in:   ing("testspace", "testname"),
		state: []runtime.Object{
			svc("servicens", "servicename", func(svc *corev1.Service) {
				svc.Spec.Type = corev1.ServiceTypeExternalName
				svc.Spec.ExternalName = "example.com"
				svc.Spec.Ports = nil
			}),
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(testspace/testname).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							"rewritten.example.com"),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "testspace",
					Name:      "testname",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						[]*endpoint.LbEndpoint{envoy.NewLBEndpoint("example.com", 80)},
						false,
						nil,
						v3.Cluster_LOGICAL_DNS,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		name: "missing service",
		in:   ing("testspace", "testname"),
	}, {
		name:  "missing endpoints",
		in:    ing("testspace", "testname"),
		state: []runtime.Object{svc("servicens", "servicename")},
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := defaultConfig.DeepCopy()
			ctx := (&testConfigStore{config: cfg}).ToContext(context.Background())

			kubeclient := fake.NewSimpleClientset(test.state...)

			translator := newTestIngressTranslator(ctx, kubeclient)

			got, err := translator.translateIngress(ctx, test.in)
			assert.Equal(t, err != nil, test.wantErr)
			assert.DeepEqual(t, got, test.want,
				cmp.AllowUnexported(translatedIngress{}),
				protocmp.Transform(),
			)
		})
	}
}

type testConfigStore struct {
	config *config.Config
}

func (t *testConfigStore) ToContext(ctx context.Context) context.Context {
	return config.ToContext(ctx, t.config)
}

var (
	defaultConfig = &config.Config{
		Kourier: &config.Kourier{},
		Network: &netconfig.Config{
			ExternalDomainTLS: false,
		},
	}
	upstreamTLSConfig = &config.Config{
		Kourier: &config.Kourier{},
		Network: &netconfig.Config{
			ExternalDomainTLS: false,
			SystemInternalTLS: netconfig.EncryptionEnabled,
		},
	}
)

// TestIngressTranslatorWithHTTPOptionDisabled runs same redirect test in TestIngressTranslator with KOURIER_HTTPOPTION_DISABLED env value.
func TestIngressTranslatorWithHTTPOptionDisabled(t *testing.T) {
	tests := []struct {
		name  string
		in    *v1alpha1.Ingress
		state []runtime.Object
		want  *translatedIngress
	}{{
		name: "external-domain-tls redirect",
		in: ing("testspace", "testname", func(ing *v1alpha1.Ingress) {
			ing.Spec.TLS = []v1alpha1.IngressTLS{{
				Hosts:           []string{"foo.example.com"},
				SecretNamespace: "secretns",
				SecretName:      "secretname",
			}}
			ing.Spec.HTTPOption = v1alpha1.HTTPOptionRedirected
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			secret,
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(testspace/testname).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							"rewritten.example.com"),
					},
				),
			}
			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "testspace",
					Name:      "testname",
				},
				externalSNIMatches: []*envoy.SNIMatch{{
					Hosts: []string{"foo.example.com"},
					CertSource: types.NamespacedName{
						Namespace: "secretns",
						Name:      "secretname",
					},
					CertificateChain: secretCert,
					PrivateKey:       privateKey,
				}},
				localSNIMatches: []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbEndpoints,
						false,
						nil,
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: vHosts,
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		// cluster-local-domain-tls is not affected by HTTPOption.
		name: "cluster-local-domain-tls redirect",
		in: ing("testspace", "testname", func(ing *v1alpha1.Ingress) {
			ing.Spec.TLS = []v1alpha1.IngressTLS{{
				Hosts:           []string{"foo.example.com"},
				SecretNamespace: "secretns",
				SecretName:      "secretname",
			}}
			ing.Spec.HTTPOption = v1alpha1.HTTPOptionRedirected
			ing.Spec.Rules[0].Visibility = v1alpha1.IngressVisibilityClusterLocal
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			secret,
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(testspace/testname).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(testspace/testname).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							"rewritten.example.com"),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "testspace",
					Name:      "testname",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches: []*envoy.SNIMatch{{
					Hosts: []string{"foo.example.com"},
					CertSource: types.NamespacedName{
						Namespace: "secretns",
						Name:      "secretname",
					},
					CertificateChain: secretCert,
					PrivateKey:       privateKey,
				}},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbEndpoints,
						false,
						nil,
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    []*route.VirtualHost{},
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    vHosts,
			}
		}(),
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("KOURIER_HTTPOPTION_DISABLED", "true")
			cfg := defaultConfig.DeepCopy()
			ctx := (&testConfigStore{config: cfg}).ToContext(context.Background())
			kubeclient := fake.NewSimpleClientset(test.state...)

			translator := newTestIngressTranslator(ctx, kubeclient)

			got, err := translator.translateIngress(ctx, test.in)
			assert.NilError(t, err)
			assert.DeepEqual(t, got, test.want,
				cmp.AllowUnexported(translatedIngress{}),
				protocmp.Transform(),
			)
		})
	}
}

func TestIngressTranslatorWithUpstreamTLS(t *testing.T) {
	tests := []struct {
		name    string
		in      *v1alpha1.Ingress
		state   []runtime.Object
		want    *translatedIngress
		wantErr bool
	}{{
		name: "simple",
		in: ing("simplens", "simplename", func(ing *v1alpha1.Ingress) {
			ing.Spec.Rules[0].HTTP.Paths[0].RewriteHost = ""
			ing.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(443)
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			caSecret,
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(simplens/simplename).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(simplens/simplename).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							""),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "simplens",
					Name:      "simplename",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbHTTPSEndpoints,
						false,
						&envoycorev3.TransportSocket{
							Name:       wellknown.TransportSocketTls,
							ConfigType: typedConfig(false, secretCert),
						},
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		name: "http2",
		in: ing("simplens", "simplename", func(ing *v1alpha1.Ingress) {
			ing.Spec.Rules[0].HTTP.Paths[0].RewriteHost = ""
			ing.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(443)
		}),
		state: []runtime.Object{
			svc("servicens", "servicename", func(service *corev1.Service) {
				service.Spec.Ports = []corev1.ServicePort{{
					Name:       "http2",
					TargetPort: intstr.FromInt(8080),
				}, {
					Name:       "https",
					Port:       443,
					TargetPort: intstr.FromInt(8443),
				}}
			}),
			eps("servicens", "servicename"),
			caSecret,
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(simplens/simplename).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(simplens/simplename).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							""),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "simplens",
					Name:      "simplename",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbHTTPSEndpoints,
						true, /* http2 */
						&envoycorev3.TransportSocket{
							Name:       wellknown.TransportSocketTls,
							ConfigType: typedConfig(true, secretCert),
						},
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		name: "http and https",
		in: ing("simplens", "simplename", func(ing *v1alpha1.Ingress) {
			ing.Spec.Rules[0].HTTP.Paths[0].RewriteHost = ""
			ing.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(443)
		}),
		state: []runtime.Object{
			svc("servicens", "servicename", func(service *corev1.Service) {
				service.Spec.Ports = []corev1.ServicePort{{
					Name:       "http",
					Port:       80,
					TargetPort: intstr.FromInt(8080),
				}, {
					Name:       "https",
					Port:       443,
					TargetPort: intstr.FromInt(8443),
				}}
			}),
			eps("servicens", "servicename"),
			caSecret,
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(simplens/simplename).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(simplens/simplename).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							""),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "simplens",
					Name:      "simplename",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbHTTPSEndpoints,
						false, /* http2 */
						&envoycorev3.TransportSocket{
							Name:       wellknown.TransportSocketTls,
							ConfigType: typedConfig(false, secretCert),
						},
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		name: "http2 and https",
		in: ing("simplens", "simplename", func(ing *v1alpha1.Ingress) {
			ing.Spec.Rules[0].HTTP.Paths[0].RewriteHost = ""
			ing.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(443)
		}),
		state: []runtime.Object{
			svc("servicens", "servicename", func(service *corev1.Service) {
				service.Spec.Ports = []corev1.ServicePort{{
					Name:       "http2",
					Port:       80,
					TargetPort: intstr.FromInt(8080),
				}, {
					Name:       "https",
					Port:       443,
					TargetPort: intstr.FromInt(8443),
				}}
			}),
			eps("servicens", "servicename"),
			caSecret,
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(simplens/simplename).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(simplens/simplename).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							""),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "simplens",
					Name:      "simplename",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbHTTPSEndpoints,
						true, /* http2 */
						&envoycorev3.TransportSocket{
							Name:       wellknown.TransportSocketTls,
							ConfigType: typedConfig(true, secretCert),
						},
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		name: "valid CAs from secret and configmap",
		in: ing("simplens", "simplename", func(ing *v1alpha1.Ingress) {
			ing.Spec.Rules[0].HTTP.Paths[0].RewriteHost = ""
			ing.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(443)
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			caSecret,
			validCAConfigmap,
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(simplens/simplename).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(simplens/simplename).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							""),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "simplens",
					Name:      "simplename",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbHTTPSEndpoints,
						false,
						&envoycorev3.TransportSocket{
							Name:       wellknown.TransportSocketTls,
							ConfigType: typedConfig(false, combineCerts(secretCert, configmapCert)),
						},
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		name: "valid CA from configmap",
		in: ing("simplens", "simplename", func(ing *v1alpha1.Ingress) {
			ing.Spec.Rules[0].HTTP.Paths[0].RewriteHost = ""
			ing.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(443)
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			func() runtime.Object {
				s := caSecret.DeepCopy()
				delete(s.Data, certificates.CaCertName)
				return s
			}(),
			validCAConfigmap,
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(simplens/simplename).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(simplens/simplename).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							""),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "simplens",
					Name:      "simplename",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						lbHTTPSEndpoints,
						false,
						&envoycorev3.TransportSocket{
							Name:       wellknown.TransportSocketTls,
							ConfigType: typedConfig(false, configmapCert),
						},
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}, {
		name: "invalid CA from configmap",
		in: ing("simplens", "simplename", func(ing *v1alpha1.Ingress) {
			ing.Spec.Rules[0].HTTP.Paths[0].RewriteHost = ""
			ing.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(443)
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			func() runtime.Object {
				s := caSecret.DeepCopy()
				delete(s.Data, certificates.CaCertName)
				return s
			}(),
			invalidCAConfigmap,
		},
		wantErr: true,
	}, {
		name: "partially valid CA from configmap",
		in: ing("simplens", "simplename", func(ing *v1alpha1.Ingress) {
			ing.Spec.Rules[0].HTTP.Paths[0].RewriteHost = ""
			ing.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(443)
		}),
		state: []runtime.Object{
			svc("servicens", "servicename"),
			eps("servicens", "servicename"),
			func() runtime.Object {
				s := caSecret.DeepCopy()
				delete(s.Data, certificates.CaCertName)
				return s
			}(),
			partiallyValidCAConfigmap,
		},
		wantErr: true,
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := upstreamTLSConfig.DeepCopy()
			ctx := (&testConfigStore{config: cfg}).ToContext(context.Background())

			kubeclient := fake.NewSimpleClientset(test.state...)

			translator := newTestIngressTranslator(ctx, kubeclient)

			got, err := translator.translateIngress(ctx, test.in)
			assert.Equal(t, err != nil, test.wantErr)
			assert.DeepEqual(t, got, test.want,
				cmp.AllowUnexported(translatedIngress{}),
				protocmp.Transform(),
			)
		})
	}
}

func TestIngressTranslatorHTTP01Challenge(t *testing.T) {
	test := struct {
		name  string
		in    *v1alpha1.Ingress
		state []runtime.Object
		want  *translatedIngress
	}{
		name: "http01-challenge",
		in:   ingHTTP01Challenge("simplens", "simplename"),
		state: []runtime.Object{
			svc("simplens", "cm-acme-http-solver", func(service *corev1.Service) {
				service.Spec.Ports = []corev1.ServicePort{{
					Name:       "http01-challenge",
					TargetPort: intstr.FromInt(8089),
				}}
			}),
			eps("simplens", "cm-acme-http-solver", func(slice *discoveryv1.EndpointSlice) {
				slice.Endpoints = []discoveryv1.Endpoint{
					{
						Addresses: []string{"2.2.2.2"},
						Conditions: discoveryv1.EndpointConditions{
							Ready: ptr.To(true),
						},
					},
				}
			}),
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHostWithExtAuthz(
					"(simplens/simplename).Domain[foo.example.com]",
					map[string]string{"client": "kourier", "visibility": "ExternalIP"},
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRouteExtAuthzDisabled(
							"(simplens/simplename).Domain[foo.example.com].Paths[/.well-known/acme-challenge/-VwB1vAXWaN6mVl3-6JVFTEvf7acguaFDUxsP9UzRkE]",
							nil,
							"/.well-known/acme-challenge/-VwB1vAXWaN6mVl3-6JVFTEvf7acguaFDUxsP9UzRkE",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("simplens/cm-acme-http-solver", 100, nil),
							},
							0,
							nil,
							""),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "simplens",
					Name:      "simplename",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"simplens/cm-acme-http-solver",
						5*time.Second,
						lbEndpointHTTP01Challenge,
						false,
						nil,
						v3.Cluster_STATIC,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}

	t.Run(test.name, func(t *testing.T) {
		ctx, _ := pkgtest.SetupFakeContext(t)
		cfg := defaultConfig.DeepCopy()
		cfg.Kourier.ExternalAuthz.Enabled = true
		ctx = (&testConfigStore{config: cfg}).ToContext(ctx)

		kubeclient := fake.NewSimpleClientset(test.state...)

		translator := newTestIngressTranslator(ctx, kubeclient)

		got, err := translator.translateIngress(ctx, test.in)

		assert.NilError(t, err)
		assert.DeepEqual(t, got, test.want,
			cmp.AllowUnexported(translatedIngress{}),
			protocmp.Transform(),
		)
	})
}

func TestIngressTranslatorDomainMappingDisableHTTP2(t *testing.T) {
	test := struct {
		name  string
		in    *v1alpha1.Ingress
		state []runtime.Object
		want  *translatedIngress
	}{
		name: "disable http2",
		in: ing("simplens", "simplename", func(ing *v1alpha1.Ingress) {
			ing.Annotations = map[string]string{"kourier.knative.dev/disable-http2": "true"}
			ing.Spec.Rules[0].HTTP.Paths[0].RewriteHost = "bar.default.svc.cluster.local"
			ing.Spec.Rules[0].HTTP.Paths[0].Splits[0].ServicePort = intstr.FromInt(80)
		}),
		state: []runtime.Object{
			svc("servicens", "servicename", func(service *corev1.Service) {
				service.Spec.Type = corev1.ServiceTypeExternalName
				service.Spec.ExternalName = "kourier-internal.kourier-system.svc.cluster.local"
				service.Spec.Ports = []corev1.ServicePort{{
					Name:       "http2",
					Port:       int32(80),
					TargetPort: intstr.FromInt(80),
				}}
			}),
			eps("servicens", "servicename"),
			caSecret,
		},
		want: func() *translatedIngress {
			vHosts := []*route.VirtualHost{
				envoy.NewVirtualHost(
					"(simplens/simplename).Domain[foo.example.com]",
					[]string{"foo.example.com", "foo.example.com:*"},
					[]*route.Route{
						envoy.NewRoute(
							"(simplens/simplename).Domain[foo.example.com].Paths[/test]",
							[]*route.HeaderMatcher{{
								Name: "testheader",
								HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
									StringMatch: &envoymatcherv3.StringMatcher{
										MatchPattern: &envoymatcherv3.StringMatcher_Exact{
											Exact: "foo",
										},
									},
								},
							}},
							"/test",
							[]*route.WeightedCluster_ClusterWeight{
								envoy.NewWeightedCluster("servicens/servicename", 100, map[string]string{"baz": "gna"}),
							},
							0,
							map[string]string{"foo": "bar"},
							"bar.default.svc.cluster.local"),
					},
				),
			}

			return &translatedIngress{
				name: types.NamespacedName{
					Namespace: "simplens",
					Name:      "simplename",
				},
				externalSNIMatches: []*envoy.SNIMatch{},
				localSNIMatches:    []*envoy.SNIMatch{},
				clusters: []*v3.Cluster{
					envoy.NewCluster(
						"servicens/servicename",
						5*time.Second,
						[]*endpoint.LbEndpoint{
							envoy.NewLBEndpoint("kourier-internal.kourier-system.svc.cluster.local", 80),
						},
						false, /* http2 */
						nil,
						v3.Cluster_LOGICAL_DNS,
					),
				},
				externalVirtualHosts:    vHosts,
				externalTLSVirtualHosts: []*route.VirtualHost{},
				localVirtualHosts:       vHosts,
				localTLSVirtualHosts:    []*route.VirtualHost{},
			}
		}(),
	}

	t.Run(test.name, func(t *testing.T) {
		cfg := upstreamTLSConfig.DeepCopy()
		ctx := (&testConfigStore{config: cfg}).ToContext(context.Background())

		kubeclient := fake.NewSimpleClientset(test.state...)

		translator := newTestIngressTranslator(ctx, kubeclient)

		got, err := translator.translateIngress(ctx, test.in)
		assert.NilError(t, err)
		assert.DeepEqual(t, got, test.want,
			cmp.AllowUnexported(translatedIngress{}),
			protocmp.Transform(),
		)
	})
}

func ing(ns, name string, opts ...func(*v1alpha1.Ingress)) *v1alpha1.Ingress {
	ingress := &v1alpha1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
		},
		Spec: v1alpha1.IngressSpec{
			Rules: []v1alpha1.IngressRule{{
				Hosts:      []string{"foo.example.com"},
				Visibility: v1alpha1.IngressVisibilityExternalIP,
				HTTP: &v1alpha1.HTTPIngressRuleValue{
					Paths: []v1alpha1.HTTPIngressPath{{
						RewriteHost: "rewritten.example.com",
						Headers: map[string]v1alpha1.HeaderMatch{
							"testheader": {Exact: "foo"},
						},
						Path: "/test",
						AppendHeaders: map[string]string{
							"foo": "bar",
						},
						Splits: []v1alpha1.IngressBackendSplit{{
							Percent: 100,
							AppendHeaders: map[string]string{
								"baz": "gna",
							},
							IngressBackend: v1alpha1.IngressBackend{
								ServiceNamespace: "servicens",
								ServiceName:      "servicename",
								ServicePort:      intstr.FromString("http"),
							},
						}},
					}},
				},
			}},
		},
	}

	for _, opt := range opts {
		opt(ingress)
	}

	return ingress
}

func svc(ns, name string, opts ...func(*corev1.Service)) *corev1.Service {
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
		},
		Spec: corev1.ServiceSpec{
			Type:      corev1.ServiceTypeClusterIP,
			ClusterIP: "1.1.1.1",
			Ports: []corev1.ServicePort{{
				Name:       "foo",
				Port:       1337,
				TargetPort: intstr.FromInt(1338),
			}, {
				Name:       "http",
				Port:       80,
				TargetPort: intstr.FromInt(8080),
			}, {
				Name:       "https",
				Port:       443,
				TargetPort: intstr.FromInt(8443),
			}},
		},
	}

	for _, opt := range opts {
		opt(service)
	}

	return service
}

func eps(ns, name string, opts ...func(slice *discoveryv1.EndpointSlice)) *discoveryv1.EndpointSlice {
	endpointSlice := &discoveryv1.EndpointSlice{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name + "-abc",
			Labels: map[string]string{
				discoveryv1.LabelServiceName: name,
			},
		},
		AddressType: discoveryv1.AddressTypeIPv4,
		Endpoints: []discoveryv1.Endpoint{
			{
				Addresses: []string{"2.2.2.2"},
				Conditions: discoveryv1.EndpointConditions{
					Ready: ptr.To(true),
				},
			},
			{
				Addresses: []string{"3.3.3.3"},
				Conditions: discoveryv1.EndpointConditions{
					Ready: ptr.To(true),
				},
			},
			{
				Addresses: []string{"4.4.4.4"},
				Conditions: discoveryv1.EndpointConditions{
					Ready: ptr.To(true),
				},
			},
			{
				Addresses: []string{"5.5.5.5"},
				Conditions: discoveryv1.EndpointConditions{
					Ready: ptr.To(true),
				},
			},
		},
	}

	for _, opt := range opts {
		opt(endpointSlice)
	}

	return endpointSlice
}

func ingHTTP01Challenge(ns, name string, opts ...func(*v1alpha1.Ingress)) *v1alpha1.Ingress {
	ingress := &v1alpha1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns,
			Name:      name,
		},
		Spec: v1alpha1.IngressSpec{
			Rules: []v1alpha1.IngressRule{{
				Hosts:      []string{"foo.example.com"},
				Visibility: v1alpha1.IngressVisibilityExternalIP,
				HTTP: &v1alpha1.HTTPIngressRuleValue{
					Paths: []v1alpha1.HTTPIngressPath{{
						Path: "/.well-known/acme-challenge/-VwB1vAXWaN6mVl3-6JVFTEvf7acguaFDUxsP9UzRkE",
						Splits: []v1alpha1.IngressBackendSplit{
							{
								Percent: 100,
								IngressBackend: v1alpha1.IngressBackend{
									ServiceNamespace: ns,
									ServiceName:      "cm-acme-http-solver",
									ServicePort:      intstr.FromString("http01-challenge"),
								},
							},
						},
					}},
				},
			}},
		},
	}

	for _, opt := range opts {
		opt(ingress)
	}

	return ingress
}

func getConfigmaps(ctx context.Context, kubeclient *fake.Clientset) ([]*corev1.ConfigMap, error) {
	cms, err := kubeclient.CoreV1().ConfigMaps(system.Namespace()).List(ctx, metav1.ListOptions{LabelSelector: networking.TrustBundleLabelKey})
	if err != nil {
		return nil, err
	}
	result := make([]*corev1.ConfigMap, 0)
	for _, c := range cms.Items {
		ci := c
		result = append(result, &ci)
	}
	return result, nil
}

func getEndpointSlicesForService(ctx context.Context, kubeclient *fake.Clientset, ns, name string) ([]*discoveryv1.EndpointSlice, error) {
	labelSelector := metav1.LabelSelector{
		MatchLabels: map[string]string{
			discoveryv1.LabelServiceName: name,
		},
	}
	selector, err := metav1.LabelSelectorAsSelector(&labelSelector)
	if err != nil {
		return nil, err
	}
	slices, err := kubeclient.DiscoveryV1().EndpointSlices(ns).List(ctx, metav1.ListOptions{LabelSelector: selector.String()})
	if err != nil {
		return nil, err
	}
	result := make([]*discoveryv1.EndpointSlice, 0)
	for _, s := range slices.Items {
		si := s
		result = append(result, &si)
	}
	return result, nil
}

func newTestIngressTranslator(ctx context.Context, kubeclient *fake.Clientset) IngressTranslator {
	return NewIngressTranslator(
		func(ns, name string) (*corev1.Secret, error) {
			return kubeclient.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
		},
		func(_ string) ([]*corev1.ConfigMap, error) {
			return getConfigmaps(ctx, kubeclient)
		},
		func(ns, name string) ([]*discoveryv1.EndpointSlice, error) {
			return getEndpointSlicesForService(ctx, kubeclient, ns, name)
		},
		func(ns, name string) (*corev1.Service, error) {
			return kubeclient.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
		},
		&pkgtest.FakeTracker{},
	)
}

var lbEndpoints = []*endpoint.LbEndpoint{
	envoy.NewLBEndpoint("2.2.2.2", 8080),
	envoy.NewLBEndpoint("3.3.3.3", 8080),
	envoy.NewLBEndpoint("4.4.4.4", 8080),
	envoy.NewLBEndpoint("5.5.5.5", 8080),
}

var lbHTTPSEndpoints = []*endpoint.LbEndpoint{
	envoy.NewLBEndpoint("2.2.2.2", 8443),
	envoy.NewLBEndpoint("3.3.3.3", 8443),
	envoy.NewLBEndpoint("4.4.4.4", 8443),
	envoy.NewLBEndpoint("5.5.5.5", 8443),
}

var lbEndpointHTTP01Challenge = []*endpoint.LbEndpoint{
	envoy.NewLBEndpoint("2.2.2.2", 8089),
}

var (
	secretCert    = []byte(rsaSecretCertPEM)
	configmapCert = []byte(rsaConfigmapCertPEM)
	invalidCert   = []byte(invalidRsaCertPEM)
	privateKey    = []byte(rsaKeyPEM)
	secret        = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "secretns",
			Name:      "secretname",
		},
		Data: map[string][]byte{
			"tls.crt": secretCert,
			"tls.key": privateKey,
		},
	}
	invalidSecret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "secretns",
			Name:      "secretname",
		},
		Data: map[string][]byte{
			"tls.crt": invalidCert,
			"tls.key": privateKey,
		},
	}
	caSecret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "knative-testing",
			Name:      netconfig.ServingRoutingCertName,
		},
		Data: map[string][]byte{
			certificates.CaCertName: secretCert,
		},
	}
	validCAConfigmap = &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "knative-testing",
			Name:      "valid-ca",
			Labels: map[string]string{
				networking.TrustBundleLabelKey: "true",
			},
		},
		Data: map[string]string{
			certificates.CaCertName: string(configmapCert),
		},
	}
	invalidCAConfigmap = &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "knative-testing",
			Name:      "invalid-ca",
			Labels: map[string]string{
				networking.TrustBundleLabelKey: "true",
			},
		},
		Data: map[string]string{
			certificates.CaCertName: "NOT A VALID CA",
		},
	}
	partiallyValidCAConfigmap = &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "knative-testing",
			Name:      "partially-valid-ca",
			Labels: map[string]string{
				networking.TrustBundleLabelKey: "true",
			},
		},
		Data: map[string]string{
			certificates.CaCertName: string(configmapCert) + "\n" + string(invalidCert),
		},
	}
)

func typedConfig(http2 bool, expectedCert []byte) *envoycorev3.TransportSocket_TypedConfig {
	alpn := []string{""}
	if http2 {
		alpn = []string{"h2"}
	}
	tlsAny, _ := anypb.New(&auth.UpstreamTlsContext{
		CommonTlsContext: &auth.CommonTlsContext{
			AlpnProtocols: alpn,
			TlsParams: &auth.TlsParameters{
				TlsMinimumProtocolVersion: auth.TlsParameters_TLSv1_3,
				TlsMaximumProtocolVersion: auth.TlsParameters_TLSv1_3,
			},
			ValidationContextType: &auth.CommonTlsContext_ValidationContext{
				ValidationContext: &auth.CertificateValidationContext{
					TrustedCa: &envoycorev3.DataSource{
						Specifier: &envoycorev3.DataSource_InlineBytes{
							InlineBytes: expectedCert,
						},
					},
					MatchTypedSubjectAltNames: []*auth.SubjectAltNameMatcher{{
						SanType: auth.SubjectAltNameMatcher_DNS,
						Matcher: &envoymatcherv3.StringMatcher{
							MatchPattern: &envoymatcherv3.StringMatcher_Exact{
								// SAN of Activator
								Exact: certificates.DataPlaneRoutingSAN,
							},
						},
					}, {
						SanType: auth.SubjectAltNameMatcher_DNS,
						Matcher: &envoymatcherv3.StringMatcher{
							MatchPattern: &envoymatcherv3.StringMatcher_Exact{
								// SAN of Queue-Proxy in target namespace
								Exact: certificates.DataPlaneUserSAN("servicens"),
							},
						},
					}},
				},
			},
		},
	})
	return &envoycorev3.TransportSocket_TypedConfig{
		TypedConfig: tlsAny,
	}
}

var invalidRsaCertPEM = `-----BEGIN CERTIFICATE-----
INVALID
-----END CERTIFICATE-----
`

// Copied from https://go.dev/src/crypto/tls/tls_test.go
var rsaSecretCertPEM = `-----BEGIN CERTIFICATE-----
MIIB0zCCAX2gAwIBAgIJAI/M7BYjwB+uMA0GCSqGSIb3DQEBBQUAMEUxCzAJBgNV
BAYTAkFVMRMwEQYDVQQIDApTb21lLVN0YXRlMSEwHwYDVQQKDBhJbnRlcm5ldCBX
aWRnaXRzIFB0eSBMdGQwHhcNMTIwOTEyMjE1MjAyWhcNMTUwOTEyMjE1MjAyWjBF
MQswCQYDVQQGEwJBVTETMBEGA1UECAwKU29tZS1TdGF0ZTEhMB8GA1UECgwYSW50
ZXJuZXQgV2lkZ2l0cyBQdHkgTHRkMFwwDQYJKoZIhvcNAQEBBQADSwAwSAJBANLJ
hPHhITqQbPklG3ibCVxwGMRfp/v4XqhfdQHdcVfHap6NQ5Wok/4xIA+ui35/MmNa
rtNuC+BdZ1tMuVCPFZcCAwEAAaNQME4wHQYDVR0OBBYEFJvKs8RfJaXTH08W+SGv
zQyKn0H8MB8GA1UdIwQYMBaAFJvKs8RfJaXTH08W+SGvzQyKn0H8MAwGA1UdEwQF
MAMBAf8wDQYJKoZIhvcNAQEFBQADQQBJlffJHybjDGxRMqaRmDhX0+6v02TUKZsW
r5QuVbpQhH6u+0UgcW0jp9QwpxoPTLTWGXEWBBBurxFwiCBhkQ+V
-----END CERTIFICATE-----
`

// Selfsigned CA for testing trust-bundles
var rsaConfigmapCertPEM = `-----BEGIN CERTIFICATE-----
MIIDDTCCAfWgAwIBAgIQMQuip05h7NLQq2TB+j9ZmTANBgkqhkiG9w0BAQsFADAW
MRQwEgYDVQQDEwtrbmF0aXZlLmRldjAeFw0yMzExMjIwOTAwNDhaFw0yNDAyMjAw
OTAwNDhaMBYxFDASBgNVBAMTC2tuYXRpdmUuZGV2MIIBIjANBgkqhkiG9w0BAQEF
AAOCAQ8AMIIBCgKCAQEA3clC3CV7sy0TpUKNuTku6QmP9z8JUCbLCPCLACCUc1zG
FEokqOva6TakgvAntXLkB3TEsbdCJlNm6qFbbko6DBfX6rEggqZs40x3/T+KH66u
4PvMT3fzEtaMJDK/KQOBIvVHrKmPkvccUYK/qWY7rgBjVjjLVSJrCn4dKaEZ2JNr
Fd0KNnaaW/dP9/FvviLqVJvHnTMHH5qyRRr1kUGTrc8njRKwpHcnUdauiDoWRKxo
Zlyy+MhQfdbbyapX984WsDjCvrDXzkdGgbRNAf+erl6yUm6pHpQhyFFo/zndx6Uq
QXA7jYvM2M3qCnXmaFowidoLDsDyhwoxD7WT8zur/QIDAQABo1cwVTAOBgNVHQ8B
Af8EBAMCAgQwEwYDVR0lBAwwCgYIKwYBBQUHAwEwDwYDVR0TAQH/BAUwAwEB/zAd
BgNVHQ4EFgQU7p4VuECNOcnrP9ulOjc4J37Q2VUwDQYJKoZIhvcNAQELBQADggEB
AAv26Vnk+ptQrppouF7yHV8fZbfnehpm07HIZkmnXO2vAP+MZJDNrHjy8JAVzXjt
+OlzqAL0cRQLsUptB0btoJuw23eq8RXgJo05OLOPQ2iGNbAATQh2kLwBWd/CMg+V
KJ4EIEpF4dmwOohsNR6xa/JoArIYH0D7gh2CwjrdGZr/tq1eMSL+uZcuX5OiE44A
2oXF9/jsqerOcH7QUMejSnB8N7X0LmUvH4jAesQgr7jo1JTOBs7GF6wb+U76NzFa
8ms2iAWhoplQ+EHR52wffWb0k6trXspq4O6v/J+nq9Ky3vC36so+G1ZFkMhCdTVJ
ZmrBsSMWeT2l07qeei2UFRU=
-----END CERTIFICATE-----`

var rsaKeyPEM = testingKey(`-----BEGIN RSA TESTING KEY-----
MIIBOwIBAAJBANLJhPHhITqQbPklG3ibCVxwGMRfp/v4XqhfdQHdcVfHap6NQ5Wo
k/4xIA+ui35/MmNartNuC+BdZ1tMuVCPFZcCAwEAAQJAEJ2N+zsR0Xn8/Q6twa4G
6OB1M1WO+k+ztnX/1SvNeWu8D6GImtupLTYgjZcHufykj09jiHmjHx8u8ZZB/o1N
MQIhAPW+eyZo7ay3lMz1V01WVjNKK9QSn1MJlb06h/LuYv9FAiEA25WPedKgVyCW
SmUwbPw8fnTcpqDWE3yTO3vKcebqMSsCIBF3UmVue8YU3jybC3NxuXq3wNm34R8T
xVLHwDXh/6NJAiEAl2oHGGLz64BuAfjKrqwz7qMYr9HCLIe/YsoWq/olzScCIQDi
D2lWusoe2/nEqfDVVWGWlyJ7yOmqaVm/iNUN9B2N2g==
-----END RSA TESTING KEY-----
`)

func testingKey(s string) string { return strings.ReplaceAll(s, "TESTING KEY", "PRIVATE KEY") }

func combineCerts(cert1 []byte, cert2 []byte) []byte {
	result := cert1
	result = append(result, []byte("\n")...)
	result = append(result, cert2...)
	return result
}

func TestTranslateIngress_EndpointsNotReady(t *testing.T) {
	ctx := context.Background()
	ctx = config.ToContext(ctx, &config.Config{
		Kourier: &config.Kourier{},
		Network: &netconfig.Config{},
	})

	// Create ingress pointing to a service
	ingress := ing("test-ns", "test-ingress")
	service := svc("service-ns", "service-name")

	// Create endpoint slices with only not-ready endpoints
	endpointSlicesNotReady := []*discoveryv1.EndpointSlice{
		{
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "service-ns",
				Name:      "service-name-abc",
				Labels: map[string]string{
					discoveryv1.LabelServiceName: "service-name",
				},
			},
			AddressType: discoveryv1.AddressTypeIPv4,
			Endpoints: []discoveryv1.Endpoint{
				{
					Addresses: []string{"10.1.1.1"},
					Conditions: discoveryv1.EndpointConditions{
						Ready: ptr.To(false),
					},
				},
			},
			Ports: []discoveryv1.EndpointPort{
				{
					Name:     ptr.To("http"),
					Port:     ptr.To(int32(80)),
					Protocol: ptr.To(corev1.ProtocolTCP),
				},
			},
		},
	}

	// Create translator with mocks
	translator := NewIngressTranslator(
		func(ns, name string) (*corev1.Secret, error) {
			return nil, nil
		},
		func(label string) ([]*corev1.ConfigMap, error) {
			return nil, nil
		},
		func(ns, name string) ([]*discoveryv1.EndpointSlice, error) {
			return endpointSlicesNotReady, nil
		},
		func(ns, name string) (*corev1.Service, error) {
			return service, nil
		},
		&pkgtest.FakeTracker{})

	// Translate the ingress
	result, err := translator.translateIngress(ctx, ingress)
	// Should return nil, nil when endpoints are not ready
	if err != nil {
		t.Errorf("Expected nil error, got %v", err)
	}

	if result != nil {
		t.Errorf("Expected nil result for ingress with not-ready endpoints, got %v", result)
	}
}

// TestTranslateIngressWithDuplicateDomains verifies that when multiple Ingress rules
// share the same domain (e.g., app traffic + ACME challenges), domains are deduplicated
// and routes are merged into a single VirtualHost per domain.
func TestTranslateIngressWithDuplicateDomains(t *testing.T) {
	ingress := &v1alpha1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "testns",
			Name:      "testname",
		},
		Spec: v1alpha1.IngressSpec{
			Rules: []v1alpha1.IngressRule{
				{
					Hosts:      []string{"example.com"},
					Visibility: v1alpha1.IngressVisibilityExternalIP,
					HTTP: &v1alpha1.HTTPIngressRuleValue{
						Paths: []v1alpha1.HTTPIngressPath{{
							Path: "/",
							Splits: []v1alpha1.IngressBackendSplit{{
								Percent: 100,
								IngressBackend: v1alpha1.IngressBackend{
									ServiceNamespace: "testns",
									ServiceName:      "app-svc",
									ServicePort:      intstr.FromInt(80),
								},
							}},
						}},
					},
				},
				{
					Hosts:      []string{"example.com"}, // Duplicate domain
					Visibility: v1alpha1.IngressVisibilityExternalIP,
					HTTP: &v1alpha1.HTTPIngressRuleValue{
						Paths: []v1alpha1.HTTPIngressPath{{
							Path: "/.well-known/acme-challenge/token",
							Splits: []v1alpha1.IngressBackendSplit{{
								Percent: 100,
								IngressBackend: v1alpha1.IngressBackend{
									ServiceNamespace: "testns",
									ServiceName:      "solver-svc",
									ServicePort:      intstr.FromInt(8089),
								},
							}},
						}},
					},
				},
			},
		},
	}

	state := []runtime.Object{
		svc("testns", "app-svc"),
		eps("testns", "app-svc"),
		svc("testns", "solver-svc"),
		eps("testns", "solver-svc"),
	}

	ctx, cancel, _ := pkgtest.SetupFakeContextWithCancel(t)
	defer cancel()
	ctx = (&testConfigStore{config: defaultConfig}).ToContext(ctx)

	kubeclient := fake.NewSimpleClientset(state...)
	translator := NewIngressTranslator(
		func(ns, name string) (*corev1.Secret, error) {
			return kubeclient.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
		},
		func(_ string) ([]*corev1.ConfigMap, error) {
			return getConfigmaps(ctx, kubeclient)
		},
		func(ns, name string) ([]*discoveryv1.EndpointSlice, error) {
			return getEndpointSlicesForService(ctx, kubeclient, ns, name)
		},
		func(ns, name string) (*corev1.Service, error) {
			return kubeclient.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
		},
		&pkgtest.FakeTracker{})

	result, err := translator.translateIngress(ctx, ingress)
	if err != nil {
		t.Fatalf("translateIngress() error = %v", err)
	}

	// Verify no duplicate domains across VirtualHosts
	domainCount := make(map[string]int)
	for _, vhost := range result.externalVirtualHosts {
		for _, domain := range vhost.GetDomains() {
			domainCount[domain]++
		}
	}

	for domain, count := range domainCount {
		if count > 1 {
			t.Errorf("Domain %q appears in %d VirtualHosts, expected 1 (Envoy requires unique domains)", domain, count)
		}
	}

	// Verify both routes are present
	var totalRoutes int
	for _, vhost := range result.externalVirtualHosts {
		totalRoutes += len(vhost.GetRoutes())
	}
	if totalRoutes != 2 {
		t.Errorf("Expected 2 routes total (app + ACME), got %d", totalRoutes)
	}
}

// TestRouteOrderingByPathSpecificity verifies that routes are sorted by path
// length (descending) so that more specific paths are matched first by Envoy.
// This is critical because Envoy uses first-match-wins semantics.
func TestRouteOrderingByPathSpecificity(t *testing.T) {
	// Create routes with different path lengths
	trafficRoute := envoy.NewRoute("traffic-route", nil, "/", nil, 0, nil, "")
	acmeRoute := envoy.NewRoute("acme-route", nil, "/.well-known/acme-challenge/token123", nil, 0, nil, "")
	apiRoute := envoy.NewRoute("api-route", nil, "/api/v1", nil, 0, nil, "")

	hostMap := make(map[string]*route.VirtualHost)
	host := "example.com"
	domains := domainsForHost(host)

	// Add routes in wrong order (least specific first)
	addOrAppendVirtualHost(hostMap, host, "vhost", domains, []*route.Route{trafficRoute}, false, nil)
	addOrAppendVirtualHost(hostMap, host, "vhost", domains, []*route.Route{acmeRoute}, false, nil)
	addOrAppendVirtualHost(hostMap, host, "vhost", domains, []*route.Route{apiRoute}, false, nil)

	vhosts := virtualHostMapToSlice(hostMap)

	if len(vhosts) != 1 {
		t.Fatalf("got %d vhosts, want 1", len(vhosts))
	}

	routes := vhosts[0].Routes
	if len(routes) != 3 {
		t.Fatalf("got %d routes, want 3", len(routes))
	}

	// Expect routes sorted by path length descending
	want := []string{"acme-route", "api-route", "traffic-route"}
	got := []string{routes[0].Name, routes[1].Name, routes[2].Name}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestRouteOrderingPreservesEqualLengthOrder verifies that routes with equal
// path lengths maintain their relative order (stable sort).
func TestRouteOrderingPreservesEqualLengthOrder(t *testing.T) {
	route1 := envoy.NewRoute("route-a", nil, "/foo", nil, 0, nil, "")
	route2 := envoy.NewRoute("route-b", nil, "/bar", nil, 0, nil, "")
	route3 := envoy.NewRoute("route-c", nil, "/baz", nil, 0, nil, "")

	hostMap := make(map[string]*route.VirtualHost)
	host := "example.com"
	domains := domainsForHost(host)

	addOrAppendVirtualHost(hostMap, host, "vhost", domains, []*route.Route{route1, route2, route3}, false, nil)

	vhosts := virtualHostMapToSlice(hostMap)
	routes := vhosts[0].Routes

	// Same path length, so original order preserved
	want := []string{"route-a", "route-b", "route-c"}
	got := []string{routes[0].Name, routes[1].Name, routes[2].Name}
	if !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// TestTranslateIngressWithMultipleDomainsAndPaths verifies that when an Ingress has
// multiple rules with different domains, each having multiple paths, domains are
// correctly separated and routes are properly grouped.
func TestTranslateIngressWithMultipleDomainsAndPaths(t *testing.T) {
	ingress := &v1alpha1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "testns",
			Name:      "testname",
		},
		Spec: v1alpha1.IngressSpec{
			Rules: []v1alpha1.IngressRule{
				{
					Hosts:      []string{"example.com"},
					Visibility: v1alpha1.IngressVisibilityExternalIP,
					HTTP: &v1alpha1.HTTPIngressRuleValue{
						Paths: []v1alpha1.HTTPIngressPath{{
							Path: "/",
							Splits: []v1alpha1.IngressBackendSplit{{
								Percent: 100,
								IngressBackend: v1alpha1.IngressBackend{
									ServiceNamespace: "testns",
									ServiceName:      "app-svc",
									ServicePort:      intstr.FromInt(80),
								},
							}},
						}},
					},
				},
				{
					Hosts:      []string{"example.com"}, // Same domain, different path
					Visibility: v1alpha1.IngressVisibilityExternalIP,
					HTTP: &v1alpha1.HTTPIngressRuleValue{
						Paths: []v1alpha1.HTTPIngressPath{{
							Path: "/api",
							Splits: []v1alpha1.IngressBackendSplit{{
								Percent: 100,
								IngressBackend: v1alpha1.IngressBackend{
									ServiceNamespace: "testns",
									ServiceName:      "api-svc",
									ServicePort:      intstr.FromInt(80),
								},
							}},
						}},
					},
				},
				{
					Hosts:      []string{"other.example.com"}, // Different domain
					Visibility: v1alpha1.IngressVisibilityExternalIP,
					HTTP: &v1alpha1.HTTPIngressRuleValue{
						Paths: []v1alpha1.HTTPIngressPath{{
							Path: "/",
							Splits: []v1alpha1.IngressBackendSplit{{
								Percent: 100,
								IngressBackend: v1alpha1.IngressBackend{
									ServiceNamespace: "testns",
									ServiceName:      "other-svc",
									ServicePort:      intstr.FromInt(80),
								},
							}},
						}},
					},
				},
			},
		},
	}

	state := []runtime.Object{
		svc("testns", "app-svc"),
		eps("testns", "app-svc"),
		svc("testns", "api-svc"),
		eps("testns", "api-svc"),
		svc("testns", "other-svc"),
		eps("testns", "other-svc"),
	}

	ctx, cancel, _ := pkgtest.SetupFakeContextWithCancel(t)
	defer cancel()
	ctx = (&testConfigStore{config: defaultConfig}).ToContext(ctx)

	kubeclient := fake.NewSimpleClientset(state...)
	translator := NewIngressTranslator(
		func(ns, name string) (*corev1.Secret, error) {
			return kubeclient.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
		},
		func(_ string) ([]*corev1.ConfigMap, error) {
			return getConfigmaps(ctx, kubeclient)
		},
		func(ns, name string) ([]*discoveryv1.EndpointSlice, error) {
			return getEndpointSlicesForService(ctx, kubeclient, ns, name)
		},
		func(ns, name string) (*corev1.Service, error) {
			return kubeclient.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
		},
		&pkgtest.FakeTracker{})

	result, err := translator.translateIngress(ctx, ingress)
	if err != nil {
		t.Fatalf("translateIngress() error = %v", err)
	}

	// Verify no duplicate domains across VirtualHosts
	domainCount := make(map[string]int)
	for _, vhost := range result.externalVirtualHosts {
		for _, domain := range vhost.GetDomains() {
			domainCount[domain]++
		}
	}

	for domain, count := range domainCount {
		if count > 1 {
			t.Errorf("Domain %q appears in %d VirtualHosts, expected 1", domain, count)
		}
	}

	// Verify we have exactly 2 VirtualHosts (example.com and other.example.com)
	if len(result.externalVirtualHosts) != 2 {
		t.Errorf("Expected 2 VirtualHosts, got %d", len(result.externalVirtualHosts))
	}

	// Find the VirtualHost for example.com and verify it has 2 routes
	var exampleComRoutes int
	for _, vhost := range result.externalVirtualHosts {
		for _, domain := range vhost.GetDomains() {
			if domain == "example.com" || domain == "example.com:*" {
				exampleComRoutes = len(vhost.GetRoutes())
				break
			}
		}
	}

	if exampleComRoutes != 2 {
		t.Errorf("Expected 2 routes for example.com (/ and /api), got %d", exampleComRoutes)
	}
}

// TestTranslateIngressWithMixedVisibility verifies that routes for the same domain
// with different visibility settings are correctly separated into different gateway
// configurations (local vs external).
func TestTranslateIngressWithMixedVisibility(t *testing.T) {
	ingress := &v1alpha1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "testns",
			Name:      "testname",
		},
		Spec: v1alpha1.IngressSpec{
			Rules: []v1alpha1.IngressRule{
				{
					Hosts:      []string{"example.com"},
					Visibility: v1alpha1.IngressVisibilityExternalIP,
					HTTP: &v1alpha1.HTTPIngressRuleValue{
						Paths: []v1alpha1.HTTPIngressPath{{
							Path: "/public",
							Splits: []v1alpha1.IngressBackendSplit{{
								Percent: 100,
								IngressBackend: v1alpha1.IngressBackend{
									ServiceNamespace: "testns",
									ServiceName:      "public-svc",
									ServicePort:      intstr.FromInt(80),
								},
							}},
						}},
					},
				},
				{
					Hosts:      []string{"example.com"}, // Same domain
					Visibility: v1alpha1.IngressVisibilityClusterLocal,
					HTTP: &v1alpha1.HTTPIngressRuleValue{
						Paths: []v1alpha1.HTTPIngressPath{{
							Path: "/internal",
							Splits: []v1alpha1.IngressBackendSplit{{
								Percent: 100,
								IngressBackend: v1alpha1.IngressBackend{
									ServiceNamespace: "testns",
									ServiceName:      "internal-svc",
									ServicePort:      intstr.FromInt(80),
								},
							}},
						}},
					},
				},
			},
		},
	}

	state := []runtime.Object{
		svc("testns", "public-svc"),
		eps("testns", "public-svc"),
		svc("testns", "internal-svc"),
		eps("testns", "internal-svc"),
	}

	ctx, cancel, _ := pkgtest.SetupFakeContextWithCancel(t)
	defer cancel()
	ctx = (&testConfigStore{config: defaultConfig}).ToContext(ctx)

	kubeclient := fake.NewSimpleClientset(state...)
	translator := NewIngressTranslator(
		func(ns, name string) (*corev1.Secret, error) {
			return kubeclient.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
		},
		func(_ string) ([]*corev1.ConfigMap, error) {
			return getConfigmaps(ctx, kubeclient)
		},
		func(ns, name string) ([]*discoveryv1.EndpointSlice, error) {
			return getEndpointSlicesForService(ctx, kubeclient, ns, name)
		},
		func(ns, name string) (*corev1.Service, error) {
			return kubeclient.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
		},
		&pkgtest.FakeTracker{})

	result, err := translator.translateIngress(ctx, ingress)
	if err != nil {
		t.Fatalf("translateIngress() error = %v", err)
	}

	// Verify external VirtualHosts have no duplicate domains
	externalDomainCount := make(map[string]int)
	for _, vhost := range result.externalVirtualHosts {
		for _, domain := range vhost.GetDomains() {
			externalDomainCount[domain]++
		}
	}

	for domain, count := range externalDomainCount {
		if count > 1 {
			t.Errorf("Domain %q appears in %d external VirtualHosts, expected 1", domain, count)
		}
	}

	// Verify local VirtualHosts have no duplicate domains
	localDomainCount := make(map[string]int)
	for _, vhost := range result.localVirtualHosts {
		for _, domain := range vhost.GetDomains() {
			localDomainCount[domain]++
		}
	}

	for domain, count := range localDomainCount {
		if count > 1 {
			t.Errorf("Domain %q appears in %d local VirtualHosts, expected 1", domain, count)
		}
	}

	// Verify that localVirtualHosts has both /public and /internal paths (both added to local)
	// but externalVirtualHosts only has /public
	var localRouteCount, externalRouteCount int
	for _, vhost := range result.localVirtualHosts {
		for _, domain := range vhost.GetDomains() {
			if domain == "example.com" || domain == "example.com:*" {
				localRouteCount = len(vhost.GetRoutes())
			}
		}
	}
	for _, vhost := range result.externalVirtualHosts {
		for _, domain := range vhost.GetDomains() {
			if domain == "example.com" || domain == "example.com:*" {
				externalRouteCount = len(vhost.GetRoutes())
			}
		}
	}

	if localRouteCount != 2 {
		t.Errorf("Expected 2 routes in local VirtualHost (both paths), got %d", localRouteCount)
	}

	if externalRouteCount != 1 {
		t.Errorf("Expected 1 route in external VirtualHost (only /public), got %d", externalRouteCount)
	}
}

func TestMatchHeadersFromHTTPPathIsSorted(t *testing.T) {
	httpPath := v1alpha1.HTTPIngressPath{
		Headers: map[string]v1alpha1.HeaderMatch{
			"K-Header-C": {Exact: "c"},
			"K-Header-A": {Exact: "a"},
			"K-Header-B": {Exact: "b"},
		},
	}

	exact := func(name, value string) *route.HeaderMatcher {
		return &route.HeaderMatcher{
			Name: name,
			HeaderMatchSpecifier: &route.HeaderMatcher_StringMatch{
				StringMatch: &envoymatcherv3.StringMatcher{
					MatchPattern: &envoymatcherv3.StringMatcher_Exact{Exact: value},
				},
			},
		}
	}
	want := []*route.HeaderMatcher{
		exact("K-Header-A", "a"),
		exact("K-Header-B", "b"),
		exact("K-Header-C", "c"),
	}

	// Repeat to catch a random (map) order.
	for range 10 {
		assert.DeepEqual(t, matchHeadersFromHTTPPath(httpPath), want, protocmp.Transform())
	}
}
