package kubectl

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"strings"

	"k8s.io/apimachinery/pkg/runtime"

	"github.com/loft-sh/devspace/pkg/devspace/kubectl/portforward"
	"github.com/loft-sh/devspace/pkg/util/log"
	"github.com/pkg/errors"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/client-go/transport/spdy"
)

const (
	minikubeContext         = "minikube"
	minikubeProvider        = "minikube.sigs.k8s.io"
	dockerDesktopContext    = "docker-desktop"
	dockerForDesktopContext = "docker-for-desktop"
	orbstackContext         = "orbstack"
)

// WaitStatus are the status to wait
var WaitStatus = []string{
	"ContainerCreating",
	"PodInitializing",
	"Pending",
	"Terminating",
}

// CriticalStatus container status
var CriticalStatus = map[string]bool{
	"Error":                      true,
	"Unknown":                    true,
	"ImagePullBackOff":           true,
	"CrashLoopBackOff":           true,
	"RunContainerError":          true,
	"ErrImagePull":               true,
	"CreateContainerConfigError": true,
	"InvalidImageName":           true,
}

// OkayStatus container status
var OkayStatus = map[string]bool{
	"Completed": true,
	"Running":   true,
}

var privateIPBlocks []*net.IPNet

func init() {
	for _, cidr := range []string{
		"127.0.0.0/8",    // IPv4 loopback
		"10.0.0.0/8",     // RFC1918
		"172.16.0.0/12",  // RFC1918
		"192.168.0.0/16", // RFC1918
		"::1/128",        // IPv6 loopback
		"fe80::/10",      // IPv6 link-local
		"fc00::/7",       // IPv6 unique local addr
	} {
		_, block, _ := net.ParseCIDR(cidr)
		privateIPBlocks = append(privateIPBlocks, block)
	}
}

// IsPrivateIP checks if a given ip is private
func IsPrivateIP(ip net.IP) bool {
	for _, block := range privateIPBlocks {
		if block.Contains(ip) {
			return true
		}
	}

	return false
}

// GetPodStatus returns the pod status as a string
// Taken from https://github.com/kubernetes/kubernetes/pkg/printers/internalversion/printers.go
func GetPodStatus(pod *corev1.Pod) string {
	reason := string(pod.Status.Phase)

	if pod.Status.Reason != "" {
		reason = pod.Status.Reason
	}

	initializing := false

	for i := range pod.Status.InitContainerStatuses {
		container := pod.Status.InitContainerStatuses[i]

		switch {
		case container.State.Terminated != nil && container.State.Terminated.ExitCode == 0:
			continue
		case container.State.Running != nil && pod.Spec.InitContainers[i].RestartPolicy != nil:
			continue
		case container.State.Terminated != nil:
			// initialization is failed
			if len(container.State.Terminated.Reason) == 0 {
				if container.State.Terminated.Signal != 0 {
					reason = fmt.Sprintf("Init:Signal:%d", container.State.Terminated.Signal)
				} else {
					reason = fmt.Sprintf("Init:ExitCode:%d", container.State.Terminated.ExitCode)
				}
			} else {
				reason = "Init:" + container.State.Terminated.Reason
			}
			initializing = true
		case container.State.Waiting != nil && len(container.State.Waiting.Reason) > 0 && container.State.Waiting.Reason != "PodInitializing":
			reason = "Init:" + container.State.Waiting.Reason
			initializing = true
		default:
			reason = fmt.Sprintf("Init:%d/%d", i, len(pod.Spec.InitContainers))
			initializing = true
		}
		break
	}
	if !initializing {
		hasRunning := false

		for i := len(pod.Status.ContainerStatuses) - 1; i >= 0; i-- {
			container := pod.Status.ContainerStatuses[i]

			if container.State.Waiting != nil && container.State.Waiting.Reason != "" {
				reason = container.State.Waiting.Reason
			} else if container.State.Terminated != nil && container.State.Terminated.Reason != "" {
				reason = container.State.Terminated.Reason
			} else if container.State.Terminated != nil && container.State.Terminated.Reason == "" {
				if container.State.Terminated.Signal != 0 {
					reason = fmt.Sprintf("Signal:%d", container.State.Terminated.Signal)
				} else {
					reason = fmt.Sprintf("ExitCode:%d", container.State.Terminated.ExitCode)
				}
			} else if container.Ready && container.State.Running != nil {
				hasRunning = true
			}
		}

		// change pod status back to "Running" if there is at least one container still reporting as "Running" status
		if reason == "Completed" && hasRunning {
			reason = "Running"
		}
	}

	if pod.DeletionTimestamp != nil && pod.Status.Reason == "NodeLost" {
		reason = "Unknown"
	} else if pod.DeletionTimestamp != nil {
		reason = "Terminating"
	}

	return reason
}

func EnsureNamespace(ctx context.Context, client Client, namespace string, log log.Logger) error {
	_, err := client.KubeClient().CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	if err != nil {
		if !kerrors.IsNotFound(err) {
			if kerrors.IsForbidden(err) {
				return nil
			}

			return errors.Wrap(err, "get namespace")
		}

		// create namespace
		_, err = client.KubeClient().CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		}, metav1.CreateOptions{})
		if err != nil && !kerrors.IsAlreadyExists(err) {
			return err
		}

		log.WithPrefixColor("info ", "cyan+b").Donef("Created namespace: %s", namespace)
	}

	return nil
}

// NewPortForwarder creates a new port forwarder object for the specified pods, ports and addresses
func NewPortForwarder(client Client, pod *corev1.Pod, ports []string, addresses []string, stopChan chan struct{}, readyChan chan struct{}, errorChan chan error) (*portforward.PortForwarder, error) {
	execRequest := client.KubeClient().CoreV1().RESTClient().Post().
		Resource("pods").
		Name(pod.Name).
		Namespace(pod.Namespace).
		SubResource("portforward")

	transport, upgrader, err := GetUpgraderWrapper(client)
	if err != nil {
		return nil, err
	}

	logFile := log.GetFileLogger("portforwarding")
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, "POST", execRequest.URL())

	fw, err := portforward.NewOnAddresses(dialer, addresses, ports, stopChan, readyChan, errorChan, logFile.Writer(logrus.InfoLevel, false), logFile.Writer(logrus.WarnLevel, false))
	if err != nil {
		return nil, err
	}

	return fw, nil
}

// IsLocalKubernetes returns true if the context belongs to a local Kubernetes cluster
func IsLocalKubernetes(kubeClient Client) bool {
	if kubeClient == nil {
		return false
	}

	if IsMinikubeKubernetes(kubeClient) {
		return true
	}

	context := kubeClient.CurrentContext()
	if strings.HasPrefix(context, "kind-") ||
		strings.HasPrefix(context, "vcluster-docker_") ||
		context == orbstackContext ||
		context == dockerDesktopContext ||
		context == dockerForDesktopContext {
		return true
	} else if strings.Contains(context, "vcluster_") &&
		(strings.HasSuffix(context, dockerDesktopContext) ||
			strings.HasSuffix(context, dockerForDesktopContext) ||
			strings.Contains(context, "kind-")) {
		return true
	}

	return false
}

func IsMinikubeKubernetes(kubeClient Client) bool {
	if kubeClient == nil {
		return false
	}

	context := kubeClient.CurrentContext()
	if context == minikubeContext {
		return true
	}

	if strings.Contains(context, "vcluster_") && strings.HasSuffix(context, minikubeContext) {
		return true
	}

	clientConfig := kubeClient.ClientConfig()
	if clientConfig == nil {
		return false
	}

	rawConfig, err := clientConfig.RawConfig()
	if err != nil {
		return false
	}

	return isMinikubeContext(context, rawConfig)
}

// isMinikubeContext reports whether the cluster behind the given context was
// created by minikube. The context is looked up with its presence checked: the
// context the client was created with is not necessarily the one the kubeconfig
// selects, and the selected one is not necessarily defined.
func isMinikubeContext(kubeContext string, rawConfig clientcmdapi.Config) bool {
	configContext, ok := rawConfig.Contexts[kubeContext]
	if !ok || configContext == nil {
		return false
	}

	cluster, ok := rawConfig.Clusters[configContext.Cluster]
	if !ok || cluster == nil {
		return false
	}

	for _, extension := range cluster.Extensions {
		ext, err := runtime.DefaultUnstructuredConverter.ToUnstructured(extension)
		if err != nil {
			continue
		}
		if provider, ok := ext["provider"].(string); ok && provider == minikubeProvider {
			return true
		}
	}

	return false
}

func GetKindContext(context string) string {
	if !strings.HasPrefix(context, "kind-") {
		return ""
	}

	return strings.TrimPrefix(context, "kind-")
}
