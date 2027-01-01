// Package k8stest provides an in-memory stand-in for the parts of the
// Kubernetes API that the guard uses, for tests.
package k8stest

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const token = "test-token"

// Server is a fake cluster. Set its fields before the first request.
type Server struct {
	URL string
	ca  []byte
	// PageSize is the most items per page, whatever the client asks for. It
	// doesn't apply to requests without a limit.
	PageSize int
	// Fail answers requests for a resource, such as "cronjobs", with this status.
	Fail map[string]int
	// Expire makes every request for a further page fail, as if the cluster had
	// dropped the snapshot.
	Expire bool

	mu      sync.Mutex
	objects map[string][]any // by path
	lists   int
}

// New starts a Server that stops at the end of the test.
func New(t *testing.T) *Server {
	s := &Server{PageSize: 500, objects: map[string][]any{}}
	srv := httptest.NewTLSServer(s) // clients send no token without TLS
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	s.ca = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	return s
}

// Add adds an object, given as JSON, to a resource such as "apps/v1/deployments".
func (s *Server) Add(t *testing.T, resource, object string) {
	t.Helper()
	var obj any
	if err := json.Unmarshal([]byte(object), &obj); err != nil {
		t.Fatalf("%s: %v", object, err)
	}
	path := "/apis/" + resource
	if strings.HasPrefix(resource, "v1/") {
		path = "/api/" + resource
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[path] = append(s.objects[path], obj)
}

// Lists returns how many list requests the server has answered.
func (s *Server) Lists() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lists
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	resource := filepath.Base(r.URL.Path)
	query := r.URL.Query()
	switch {
	case r.Header.Get("Authorization") != "Bearer "+token:
		fail(w, http.StatusUnauthorized, "Unauthorized")
		return
	case r.Method != http.MethodGet:
		fail(w, http.StatusMethodNotAllowed, "MethodNotAllowed")
		return
	case s.Fail[resource] != 0:
		fail(w, s.Fail[resource], "")
		return
	case s.Expire && query.Get("continue") != "":
		fail(w, http.StatusGone, "Expired")
		return
	}

	s.lists++
	items := s.objects[r.URL.Path]
	start, _ := strconv.Atoi(query.Get("continue"))
	end := len(items)
	next := ""
	if query.Get("limit") != "" && end > start+s.PageSize {
		end = start + s.PageSize
		next = strconv.Itoa(end)
	}
	write(w, http.StatusOK, map[string]any{
		"apiVersion": "v1", "kind": "List",
		"metadata": map[string]any{"resourceVersion": "1", "continue": next},
		"items":    append([]any{}, items[start:end]...),
	})
}

func fail(w http.ResponseWriter, code int, reason string) {
	write(w, code, map[string]any{
		"apiVersion": "v1", "kind": "Status", "status": "Failure", "code": code, "reason": reason,
		"message": fmt.Sprintf("stand-in failure %d %s", code, reason),
	})
}

func write(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// Kubeconfig writes a kubeconfig file with one context for each server, and
// returns its path. current may be empty.
func Kubeconfig(t *testing.T, current string, servers map[string]*Server) string {
	t.Helper()
	cfg := clientcmdapi.NewConfig()
	cfg.CurrentContext = current
	cfg.AuthInfos["user"] = &clientcmdapi.AuthInfo{Token: token}
	for name, s := range servers {
		cfg.Clusters[name] = &clientcmdapi.Cluster{Server: s.URL, CertificateAuthorityData: s.ca}
		cfg.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: "user"}
	}
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*cfg, path); err != nil {
		t.Fatal(err)
	}
	return path
}
