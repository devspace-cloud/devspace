package kubectl

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestIsMinikubeContext(t *testing.T) {
	configWith := func(clusters map[string]*clientcmdapi.Cluster, contexts map[string]*clientcmdapi.Context) clientcmdapi.Config {
		return clientcmdapi.Config{Clusters: clusters, Contexts: contexts}
	}

	tests := map[string]struct {
		kubeContext string
		config      clientcmdapi.Config
		want        bool
	}{
		"context the kubeconfig does not define": {
			kubeContext: "staging",
			config: configWith(
				map[string]*clientcmdapi.Cluster{"minikube": {}},
				map[string]*clientcmdapi.Context{"minikube": {Cluster: "minikube"}},
			),
			want: false,
		},
		"context whose cluster is not defined": {
			kubeContext: "staging",
			config: configWith(
				map[string]*clientcmdapi.Cluster{},
				map[string]*clientcmdapi.Context{"staging": {Cluster: "missing"}},
			),
			want: false,
		},
		"cluster carries the minikube provider": {
			kubeContext: "staging",
			config: configWith(
				map[string]*clientcmdapi.Cluster{"staging": {
					Extensions: map[string]runtime.Object{
						"minikube": &unstructured.Unstructured{Object: map[string]interface{}{"provider": minikubeProvider}},
					},
				}},
				map[string]*clientcmdapi.Context{"staging": {Cluster: "staging"}},
			),
			want: true,
		},
		"cluster without the minikube provider": {
			kubeContext: "staging",
			config: configWith(
				map[string]*clientcmdapi.Cluster{"staging": {}},
				map[string]*clientcmdapi.Context{"staging": {Cluster: "staging"}},
			),
			want: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := isMinikubeContext(tc.kubeContext, tc.config); got != tc.want {
				t.Errorf("isMinikubeContext(%q) = %v, want %v", tc.kubeContext, got, tc.want)
			}
		})
	}
}
