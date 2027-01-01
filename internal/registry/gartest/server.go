// Package gartest provides an in-memory stand-in for the parts of the Artifact
// Registry REST API that gar-cleanup uses, for tests.
package gartest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	artifactregistry "google.golang.org/api/artifactregistry/v1"
	"google.golang.org/api/option"
)

// Server is a fake Artifact Registry. Set its fields before the first request.
type Server struct {
	URL string
	// Repositories and Images are what the API lists. Deleting removes images.
	Repositories []*artifactregistry.Repository
	Images       []*artifactregistry.DockerImage
	// PageSize is the most items per page, whatever the client asks for.
	PageSize int
	// OnGet runs before an image is returned on its own, and may change it.
	OnGet func(*artifactregistry.DockerImage)
	// PollsUntilDone is how often a deletion reports that it is still running.
	PollsUntilDone int
	// Refuse makes the deletion of a digest fail once it is running.
	Refuse map[string]string

	mu       sync.Mutex
	polls    map[string]int
	finish   map[string]func() *artifactregistry.Operation
	requests []string
}

// New starts a Server that stops at the end of the test.
func New(t *testing.T) *Server {
	s := &Server{PageSize: 1000, polls: map[string]int{}, finish: map[string]func() *artifactregistry.Operation{}}
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	s.URL = srv.URL
	return s
}

// Options connects a client to the server, without credentials.
func (s *Server) Options() []option.ClientOption {
	return []option.ClientOption{option.WithEndpoint(s.URL), option.WithoutAuthentication()}
}

// Digests returns the digests that are still in the registry, sorted.
func (s *Server) Digests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var digests []string
	for _, img := range s.Images {
		digests = append(digests, digestOf(img))
	}
	slices.Sort(digests)
	return digests
}

// Requests returns "METHOD path?query" for each request so far, with the path
// as it was sent.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func digestOf(img *artifactregistry.DockerImage) string {
	_, digest, _ := strings.Cut(img.Name, "@")
	return digest
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r.Method+" "+r.URL.EscapedPath()+"?"+r.URL.RawQuery)
	name := strings.TrimPrefix(r.URL.Path, "/v1/")

	switch {
	case r.Method == http.MethodDelete:
		s.delete(w, name, r.URL.Query().Get("force") == "true")
	case strings.HasSuffix(name, "/repositories"):
		from, to, next := s.page(r, len(s.Repositories))
		reply(w, &artifactregistry.ListRepositoriesResponse{Repositories: s.Repositories[from:to], NextPageToken: next})
	case strings.HasSuffix(name, "/dockerImages"):
		var inRepo []*artifactregistry.DockerImage
		for _, img := range s.Images {
			if strings.HasPrefix(img.Name, name+"/") {
				inRepo = append(inRepo, img)
			}
		}
		from, to, next := s.page(r, len(inRepo))
		reply(w, &artifactregistry.ListDockerImagesResponse{DockerImages: inRepo[from:to], NextPageToken: next})
	case strings.Contains(name, "/dockerImages/"):
		i := slices.IndexFunc(s.Images, func(img *artifactregistry.DockerImage) bool { return img.Name == name })
		if i < 0 {
			fail(w, http.StatusNotFound, "image not found")
			return
		}
		img := *s.Images[i]
		if s.OnGet != nil {
			s.OnGet(&img)
		}
		reply(w, &img)
	case strings.Contains(name, "/operations/"):
		if s.polls[name]++; s.polls[name] < s.PollsUntilDone {
			reply(w, &artifactregistry.Operation{Name: name})
			return
		}
		reply(w, s.finish[name]())
	default:
		fail(w, http.StatusNotFound, "no such method: "+name)
	}
}

func (s *Server) page(r *http.Request, total int) (from, to int, next string) {
	from, _ = strconv.Atoi(r.URL.Query().Get("pageToken"))
	to = min(from+s.PageSize, total)
	if to < total {
		next = strconv.Itoa(to)
	}
	return from, to, next
}

// delete handles <repository>/packages/<package>/versions/<digest>. A package
// name with slashes must arrive with them escaped.
func (s *Server) delete(w http.ResponseWriter, version string, force bool) {
	repo, rest, _ := strings.Cut(version, "/packages/")
	pkg, digest, _ := strings.Cut(rest, "/versions/")
	if strings.Contains(pkg, "/") {
		fail(w, http.StatusBadRequest, "unescaped package name "+pkg)
		return
	}
	pkg, _ = url.PathUnescape(pkg)
	find := func() int {
		return slices.IndexFunc(s.Images, func(img *artifactregistry.DockerImage) bool {
			name, _ := url.PathUnescape(img.Name)
			return name == repo+"/dockerImages/"+pkg+"@"+digest
		})
	}
	i := find()
	if i < 0 {
		fail(w, http.StatusNotFound, "version not found")
		return
	}
	if len(s.Images[i].Tags) > 0 && !force {
		fail(w, http.StatusBadRequest, "version is tagged")
		return
	}

	op := fmt.Sprintf("%s/operations/%d", repo[:strings.Index(repo, "/repositories/")], len(s.finish))
	s.finish[op] = func() *artifactregistry.Operation {
		if msg := s.Refuse[digest]; msg != "" {
			return &artifactregistry.Operation{Name: op, Done: true, Error: &artifactregistry.Status{Code: 9, Message: msg}}
		}
		if i := find(); i >= 0 {
			s.Images = slices.Delete(s.Images, i, i+1)
		}
		return &artifactregistry.Operation{Name: op, Done: true}
	}
	if s.PollsUntilDone == 0 {
		reply(w, s.finish[op]())
		return
	}
	reply(w, &artifactregistry.Operation{Name: op})
}

func reply(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func fail(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": message}})
}
