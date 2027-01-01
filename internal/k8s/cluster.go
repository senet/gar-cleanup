package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	pageSize       = 500
	requestTimeout = time.Minute
)

// workloads are the built-in resources that name images. Pods alone aren't
// enough: a CronJob between runs, a workload scaled to zero and the earlier
// version that a rollback returns to have none. kubernetes/guard-rbac.yaml
// grants access to the same list.
var workloads = []schema.GroupVersionResource{
	{Version: "v1", Resource: "pods"},
	{Version: "v1", Resource: "podtemplates"},
	{Version: "v1", Resource: "replicationcontrollers"},
	{Group: "apps", Version: "v1", Resource: "controllerrevisions"},
	{Group: "apps", Version: "v1", Resource: "daemonsets"},
	{Group: "apps", Version: "v1", Resource: "deployments"},
	{Group: "apps", Version: "v1", Resource: "replicasets"},
	{Group: "apps", Version: "v1", Resource: "statefulsets"},
	{Group: "batch", Version: "v1", Resource: "cronjobs"},
	{Group: "batch", Version: "v1", Resource: "jobs"},
}

// Config says which clusters use the images.
type Config struct {
	// Kubeconfig is the path of a kubeconfig file. If empty, $KUBECONFIG or
	// ~/.kube/config is used.
	Kubeconfig string
	// Contexts are kubeconfig contexts, one for each cluster. If empty and
	// Kubeconfig is set, the file's current context is used.
	Contexts []string
	// InCluster adds the cluster that gar-cleanup itself runs in.
	InCluster bool
}

// Enabled reports whether c names any cluster.
func (c Config) Enabled() bool {
	return c.Kubeconfig != "" || len(c.Contexts) > 0 || c.InCluster
}

// ClusterGuard is a Guard that reads the workloads of one or more clusters.
type ClusterGuard struct {
	clusters []cluster
}

type cluster struct {
	name   string
	client dynamic.Interface
}

// NewClusterGuard prepares the connections to the clusters in cfg. It doesn't
// contact them yet.
func NewClusterGuard(cfg Config) (*ClusterGuard, error) {
	if !cfg.Enabled() {
		return nil, errors.New("no cluster given")
	}
	g := &ClusterGuard{}

	if cfg.Kubeconfig != "" || len(cfg.Contexts) > 0 {
		rules := clientcmd.NewDefaultClientConfigLoadingRules()
		rules.ExplicitPath = cfg.Kubeconfig
		raw, err := rules.Load()
		if err != nil {
			return nil, fmt.Errorf("reading the kubeconfig: %w", err)
		}
		contexts := cfg.Contexts
		if len(contexts) == 0 {
			if raw.CurrentContext == "" {
				return nil, fmt.Errorf("kubeconfig %q has no current context", cfg.Kubeconfig)
			}
			contexts = []string{raw.CurrentContext}
		}
		for _, name := range contexts {
			// Check this first: an empty name would mean the current context.
			if raw.Contexts[name] == nil {
				return nil, fmt.Errorf("the kubeconfig has no context %q", name)
			}
			rc, err := clientcmd.NewNonInteractiveClientConfig(*raw, name, nil, rules).ClientConfig()
			if err != nil {
				return nil, fmt.Errorf("kubeconfig context %q: %w", name, err)
			}
			if err := g.add(name, rc); err != nil {
				return nil, err
			}
		}
	}

	if cfg.InCluster {
		rc, err := rest.InClusterConfig()
		if err != nil {
			return nil, fmt.Errorf("connecting to the cluster gar-cleanup runs in: %w", err)
		}
		if err := g.add("in-cluster", rc); err != nil {
			return nil, err
		}
	}
	return g, nil
}

func (g *ClusterGuard) add(name string, rc *rest.Config) error {
	rc.Timeout = requestTimeout // the default is to wait forever
	client, err := dynamic.NewForConfig(rc)
	if err != nil {
		return fmt.Errorf("cluster %q: %w", name, err)
	}
	g.clusters = append(g.clusters, cluster{name, client})
	return nil
}

// InUse returns every image that the clusters' workloads name or run. It fails
// if any cluster can't be read in full.
func (g *ClusterGuard) InUse(ctx context.Context) (*Images, error) {
	images := &Images{}
	for _, c := range g.clusters {
		found, err := c.addImages(ctx, images)
		if err != nil {
			return nil, fmt.Errorf("cluster %q: %w", c.name, err)
		}
		// Even an idle cluster runs system workloads, so this one is more likely
		// the wrong cluster than one that uses no image.
		if found == 0 {
			return nil, fmt.Errorf("cluster %q has no workloads at all; if that is right, leave it out", c.name)
		}
		slog.InfoContext(ctx, "read the images a cluster uses", "cluster", c.name, "references", found)
	}
	return images, nil
}

// addImages adds the images of every workload in the cluster, and returns how
// many times one was named.
func (c cluster) addImages(ctx context.Context, images *Images) (found int, err error) {
	for _, resource := range workloads {
		err := c.list(ctx, resource, func(obj unstructured.Unstructured) {
			user := fmt.Sprintf("%s: %s %s/%s", c.name, obj.GetKind(), obj.GetNamespace(), obj.GetName())
			findImages(obj.Object, func(ref string) {
				found++
				images.Add(ref, user)
			})
		})
		if err != nil {
			return 0, fmt.Errorf("listing %s: %w", resource.Resource, err)
		}
	}
	return found, nil
}

// list calls fn for every object of a resource, in all namespaces.
func (c cluster) list(ctx context.Context, resource schema.GroupVersionResource, fn func(unstructured.Unstructured)) error {
	opts := metav1.ListOptions{Limit: pageSize}
	for {
		page, err := c.client.Resource(resource).List(ctx, opts)
		if apierrors.IsResourceExpired(err) && opts.Continue != "" {
			// Too slow for the cluster to keep its snapshot: start again in one
			// go. Seeing an object twice does no harm.
			opts = metav1.ListOptions{}
			continue
		}
		if err != nil {
			return err
		}
		for _, obj := range page.Items {
			fn(obj)
		}
		if opts.Continue = page.GetContinue(); opts.Continue == "" {
			return nil
		}
	}
}

// findImages calls add for every image that an object names. It goes by field
// name at any depth, so that it finds a pod's spec and status, the templates of
// other workloads, the earlier versions in a ControllerRevision, and fields that
// are newer than this code. Finding too much only keeps an image for longer.
func findImages(value any, add func(ref string)) {
	switch v := value.(type) {
	case map[string]any:
		for field, value := range v {
			ref, isString := value.(string)
			switch {
			case field == "metadata": // labels and annotations can have any name
			case !isString:
				findImages(value, add)
			case ref == "":
			case field == "image" || field == "imageID" || // containers
				field == "reference" || field == "imageRef": // image volumes
				add(ref)
			}
		}
	case []any:
		for _, item := range v {
			findImages(item, add)
		}
	}
}
