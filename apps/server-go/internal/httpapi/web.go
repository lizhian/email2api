package httpapi

import (
	"net/http"
	"os"
	"strings"
)

func webHandler(root *os.Root) http.HandlerFunc {
	const index = "index.html"
	if root == nil {
		return nil
	}
	if info, err := root.Stat(index); err != nil || !info.Mode().IsRegular() {
		return nil
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !strings.Contains(r.URL.Path, "/.") &&
			serveWebFile(root, strings.TrimPrefix(r.URL.Path, "/"), w, r) {
			return
		}
		if !serveWebFile(root, index, w, r) {
			writeError(w, http.StatusNotFound, "NOT_FOUND", "资源不存在")
		}
	}
}

func serveWebFile(root *os.Root, name string, w http.ResponseWriter, r *http.Request) bool {
	info, err := root.Stat(name)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	file, err := root.Open(name)
	if err != nil {
		return false
	}
	defer file.Close()
	w.Header().Set("Cache-Control", "public, max-age=0")
	http.ServeContent(w, r, name, info.ModTime(), file)
	return true
}
