package kubernetes

import (
	"fmt"
	"net/http"
	"regexp"

	clientset "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
)

// readClients returns the Sensor's Kubernetes clients for cfg. They can only
// read, whatever the credentials behind cfg allow (ADR 0003 D7).
func readClients(cfg *rest.Config) (clientset.Interface, metadata.Interface, error) {
	cfg = rest.CopyConfig(cfg)
	cfg.QPS, cfg.Burst = 20, 40
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper { return readOnly{next} })
	c, err := clientset.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	meta, err := metadata.NewForConfig(cfg)
	if err != nil {
		return nil, nil, err
	}
	return c, meta, nil
}

// readOnly refuses every request that is not a get, list, or watch, before it
// is sent.
type readOnly struct{ next http.RoundTripper }

// connects matches the subresources a GET can open a session through.
var connects = regexp.MustCompile(`/(pods|services|nodes)/[^/]+/(exec|attach|portforward|proxy)(/|$)`)

func (r readOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || connects.MatchString(req.URL.Path) {
		if req.Body != nil {
			_ = req.Body.Close() // a RoundTripper always closes the body
		}
		return nil, fmt.Errorf("the Sensor is read-only: %s %s refused", req.Method, req.URL.Path)
	}
	return r.next.RoundTrip(req)
}
