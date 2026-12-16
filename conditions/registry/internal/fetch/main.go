// Command fetch refreshes the registry's writer files from the sources recorded in sources.json.
//
// For each entry it downloads https://raw.githubusercontent.com/<repo>/<tag or commit>/<path>, writes the
// bytes unchanged to writers/<writer>.json and records their sha256 in sources.json. It is the
// only part of the registry that uses the network; the tests never do.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"time"

	"github.com/krateo-platformops/plumbing/dialguard"
)

type source struct {
	Writer string `json:"writer"`
	Repo   string `json:"repo"`
	Tag    string `json:"tag,omitempty"`
	Commit string `json:"commit,omitempty"`
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
}

// ref is the tag or the commit, whichever is set; exactly one must be.
func (s source) ref() (string, error) {
	switch {
	case s.Tag != "" && s.Commit != "":
		return "", fmt.Errorf("both tag and commit are set")
	case s.Tag != "":
		return s.Tag, nil
	case s.Commit != "":
		return s.Commit, nil
	}
	return "", fmt.Errorf("neither tag nor commit is set")
}

func main() {
	dir := flag.String("dir", "conditions/registry", "registry directory (holds sources.json and writers/)")
	flag.Parse()
	if err := run(*dir); err != nil {
		fmt.Fprintln(os.Stderr, "fetch:", err)
		os.Exit(1)
	}
}

func run(dir string) error {
	// os.Root confines every read and write to the registry directory.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	const manifest = "sources.json"
	raw, err := root.ReadFile(manifest)
	if err != nil {
		return err
	}
	var srcs []source
	if err := json.Unmarshal(raw, &srcs); err != nil {
		return fmt.Errorf("%s: %w", manifest, err)
	}
	client := dialguard.Client(30 * time.Second)
	for i := range srcs {
		s := &srcs[i]
		ref, err := s.ref()
		if err != nil {
			return fmt.Errorf("%s: %w", s.Writer, err)
		}
		body, err := get(client, fmt.Sprintf("https://raw.githubusercontent.com/%s/%s/%s", s.Repo, ref, s.Path))
		if err != nil {
			return fmt.Errorf("%s: %w", s.Writer, err)
		}
		sum := sha256.Sum256(body)
		s.SHA256 = hex.EncodeToString(sum[:])
		if err := root.WriteFile(path.Join("writers", s.Writer+".json"), body, 0o600); err != nil {
			return err
		}
		fmt.Printf("%s %s@%s %s\n", s.Writer, s.Repo, ref, s.SHA256)
	}
	out, err := json.MarshalIndent(srcs, "", "  ")
	if err != nil {
		return err
	}
	return root.WriteFile(manifest, append(out, '\n'), 0o600)
}

func get(c *http.Client, url string) ([]byte, error) {
	resp, err := c.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", url, resp.Status)
	}
	return io.ReadAll(resp.Body)
}
