package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/jeefy/booty/pkg/catalog"
)

func (s *Server) handleAppsRequest(w http.ResponseWriter, r *http.Request) {
	if s.catalogManager == nil {
		writeError(w, http.StatusServiceUnavailable, "app catalog is not configured")
		return
	}
	switch r.Method {
	case http.MethodGet:
		client, _ := s.k8sClient()
		apps := s.catalogManager.ListWithStatus(r.Context(), client)
		writeJSON(w, http.StatusOK, map[string]any{"apps": apps})
	case http.MethodPost:
		var req catalog.InstallRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
			return
		}
		app, err := s.catalogManager.Install(r.Context(), req)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, app)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleAppsSubrouteRequest(w http.ResponseWriter, r *http.Request) {
	if s.catalogManager == nil {
		writeError(w, http.StatusServiceUnavailable, "app catalog is not configured")
		return
	}
	sub := strings.TrimPrefix(r.URL.Path, "/apps/")
	sub = strings.Trim(sub, "/")

	switch {
	case sub == "catalog":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"apps": catalog.CuratedCatalog()})

	case sub == "catalog/search":
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		q := r.URL.Query().Get("q")
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		results, err := s.catalogManager.ArtifactHub.Search(r.Context(), q, limit, offset)
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"results": results})

	case strings.HasPrefix(sub, "catalog/artifacthub/"):
		if r.Method != http.MethodGet {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		parts := strings.Split(strings.TrimPrefix(sub, "catalog/artifacthub/"), "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			writeError(w, http.StatusBadRequest, "expected /apps/catalog/artifacthub/{repo}/{package}")
			return
		}
		detail, err := s.catalogManager.ArtifactHub.GetDetail(r.Context(), parts[0], parts[1])
		if err != nil {
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, detail)

	case sub == "repos":
		s.handleAppReposRequest(w, r)

	case strings.HasPrefix(sub, "repos/"):
		s.handleAppRepoItemRequest(w, r, strings.TrimPrefix(sub, "repos/"))

	default:
		s.handleAppItemRequest(w, r, sub)
	}
}

func (s *Server) handleAppReposRequest(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"repos": s.catalogManager.ListRepos()})
	case http.MethodPost:
		var req struct {
			Name string `json:"name"`
			URL  string `json:"url"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
			return
		}
		repo, err := s.catalogManager.AddRepo(req.Name, req.URL)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusCreated, repo)
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleAppRepoItemRequest(w http.ResponseWriter, r *http.Request, tail string) {
	parts := strings.Split(tail, "/")
	name := parts[0]
	if len(parts) == 2 && parts[1] == "charts" && r.Method == http.MethodGet {
		for _, repo := range s.catalogManager.ListRepos() {
			if repo.Name == name {
				charts, err := catalog.FetchHelmIndex(r.Context(), nil, repo.URL)
				if err != nil {
					writeError(w, http.StatusBadGateway, err.Error())
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"repo": repo, "charts": charts})
				return
			}
		}
		writeError(w, http.StatusNotFound, "helm repo not found")
		return
	}
	if len(parts) == 1 && r.Method == http.MethodDelete {
		if err := s.catalogManager.DeleteRepo(name); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeError(w, http.StatusNotFound, "helm repo not found")
				return
			}
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
		return
	}
	writeError(w, http.StatusMethodNotAllowed, "method not allowed")
}

func (s *Server) handleAppItemRequest(w http.ResponseWriter, r *http.Request, tail string) {
	parts := strings.Split(tail, "/")
	name := parts[0]
	if len(parts) == 2 && parts[1] == "secrets" {
		if r.Method != http.MethodPost && r.Method != http.MethodPut {
			writeError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		var req struct {
			SecretName string            `json:"secretName,omitempty"`
			Data       map[string]string `json:"data"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 512<<10)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
			return
		}
		client, err := s.k8sClient()
		if err != nil {
			writeError(w, http.StatusConflict, err.Error())
			return
		}
		if err := s.catalogManager.UpsertAppSecret(r.Context(), client, name, req.SecretName, req.Data); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeError(w, http.StatusNotFound, "app not found")
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "saved"})
		return
	}
	if len(parts) != 1 {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	switch r.Method {
	case http.MethodGet:
		app, ok := s.catalogManager.GetInstalled(name)
		if !ok {
			writeError(w, http.StatusNotFound, "app not found")
			return
		}
		writeJSON(w, http.StatusOK, app)
	case http.MethodPut, http.MethodPatch:
		var req catalog.UpdateRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2<<20)).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
			return
		}
		app, err := s.catalogManager.Update(r.Context(), name, req)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeError(w, http.StatusNotFound, "app not found")
				return
			}
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, app)
	case http.MethodDelete:
		if err := s.catalogManager.Uninstall(r.Context(), name); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				writeError(w, http.StatusNotFound, "app not found")
				return
			}
			writeError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "uninstalled"})
	default:
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}
