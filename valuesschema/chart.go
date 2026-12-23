package valuesschema

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// chart is what inference reads from one chart: its metadata, its values, its own schema if it has
// one, and its dependencies (recursively).
type chart struct {
	name        string
	chartType   string // "application" or "library"
	annotations map[string]string
	deps        []dependency
	values      *value // nil when the chart has no values.yaml
	schema      []byte // the chart's own values.schema.json, nil when absent
	subcharts   map[string]*chart
}

// dependency is one entry of Chart.yaml's dependencies: the key it appears under in the parent's
// values is its alias, else its name (helm chartutil coalesceDeps).
type dependency struct {
	name  string
	alias string
}

func (d dependency) key() string {
	if d.alias != "" {
		return d.alias
	}
	return d.name
}

type chartMeta struct {
	Name         string            `yaml:"name"`
	Type         string            `yaml:"type"`
	Annotations  map[string]string `yaml:"annotations"`
	Dependencies []struct {
		Name  string `yaml:"name"`
		Alias string `yaml:"alias"`
	} `yaml:"dependencies"`
}

// limits bound what one chart's subchart archives may unpack to, all of them together.
type limits struct {
	totalBytes int64 // content of all files
	fileBytes  int64 // content of one file
	entries    int   // archive entries of any type: each costs time or memory whatever its size
	depth      int   // nesting of subcharts, the top chart being 0
}

// helmLimits are helm's own (v3.22.2 and v4.3.3, chart loader: MaxDecompressedChartSize,
// MaxDecompressedFileSize, MaxChartTarEntryCount, MaxChartDependencyDepth), so a chart that helm
// loads is within them. Repeated here because this package imports neither helm.
var helmLimits = limits{totalBytes: 300 << 20, fileBytes: 5 << 20, entries: 50_000, depth: 30}

// maxNameBytes bounds one entry's name, which is kept in memory and counts towards none of the
// limits. It is the longest path Linux takes, so no file that was ever on a disk has a longer one.
const maxNameBytes = 4096

// budget is what is left of the limits while one chart is read. One budget goes through the whole
// tree: limits that started again in each subchart would not bound them together.
type budget struct {
	limits
	leftBytes   int64
	leftEntries int
}

func newBudget(l limits) *budget {
	return &budget{limits: l, leftBytes: l.totalBytes, leftEntries: l.entries}
}

// entry counts one archive entry, before it is looked at.
func (b *budget) entry(h *tar.Header) error {
	b.leftEntries--
	if b.leftEntries < 0 {
		return fmt.Errorf("the chart's archives have more than %d entries", b.entries)
	}
	if len(h.Name) > maxNameBytes {
		return fmt.Errorf("an entry of the chart's archives has a name of %d bytes, more than %d", len(h.Name), maxNameBytes)
	}
	if h.Size > b.fileBytes {
		return fmt.Errorf("%s is larger than %d bytes", h.Name, b.fileBytes)
	}
	return nil
}

// read reads one file and takes it off the budget. It allocates for what it reads, never for the
// size the archive states.
func (b *budget) read(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, b.leftBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > b.leftBytes {
		return nil, fmt.Errorf("the chart's archives unpack to more than %d bytes", b.totalBytes)
	}
	b.leftBytes -= int64(len(body))
	return body, nil
}

// loadChart reads the chart rooted at dir in fsys. Subcharts are read from dir/charts, as
// directories or as .tgz archives, keyed by their Chart.yaml name.
func loadChart(fsys fs.FS, dir string) (*chart, error) {
	return loadChartWithin(fsys, dir, helmLimits)
}

func loadChartWithin(fsys fs.FS, dir string, l limits) (*chart, error) {
	b := newBudget(l)
	read := func(name string) ([]byte, error) { return fs.ReadFile(fsys, path.Join(dir, name)) }
	return loadFrom(read, func() ([]subchartSource, error) { return listSubcharts(fsys, path.Join(dir, "charts"), b) }, b, 0)
}

type subchartSource struct {
	name string
	read func(string) ([]byte, error)
	list func() ([]subchartSource, error)
}

func loadFrom(read func(string) ([]byte, error), list func() ([]subchartSource, error), b *budget, depth int) (*chart, error) {
	if depth > b.depth {
		return nil, fmt.Errorf("subcharts are nested more than %d levels deep", b.depth)
	}
	raw, err := read("Chart.yaml")
	if err != nil {
		return nil, fmt.Errorf("reading Chart.yaml: %w", err)
	}
	var meta chartMeta
	if err := yaml.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("parsing Chart.yaml: %w", err)
	}
	c := &chart{name: meta.Name, chartType: meta.Type, annotations: meta.Annotations, subcharts: map[string]*chart{}}
	for _, d := range meta.Dependencies {
		c.deps = append(c.deps, dependency{name: d.Name, alias: d.Alias})
	}

	if vb, err := read("values.yaml"); err == nil {
		v, err := parseValues(vb)
		if err != nil {
			return nil, fmt.Errorf("chart %s: parsing values.yaml: %w", c.name, err)
		}
		c.values = v
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("chart %s: reading values.yaml: %w", c.name, err)
	}

	if sb, err := read("values.schema.json"); err == nil {
		c.schema = sb
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("chart %s: reading values.schema.json: %w", c.name, err)
	}

	subs, err := list()
	if err != nil {
		return nil, fmt.Errorf("chart %s: listing charts/: %w", c.name, err)
	}
	for _, s := range subs {
		sc, err := loadFrom(s.read, s.list, b, depth+1)
		if err != nil {
			return nil, fmt.Errorf("chart %s: subchart %s: %w", c.name, s.name, err)
		}
		c.subcharts[sc.name] = sc
	}
	return c, nil
}

// listSubcharts lists dir's subcharts: each directory holding a Chart.yaml, and each .tgz. A missing
// charts/ is no subcharts; any other read failure is an error.
func listSubcharts(fsys fs.FS, dir string, bud *budget) ([]subchartSource, error) {
	entries, err := fs.ReadDir(fsys, dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var out []subchartSource
	for _, e := range entries {
		p := path.Join(dir, e.Name())
		switch {
		case e.IsDir():
			sub := p
			out = append(out, subchartSource{
				name: e.Name(),
				read: func(n string) ([]byte, error) { return fs.ReadFile(fsys, path.Join(sub, n)) },
				list: func() ([]subchartSource, error) { return listSubcharts(fsys, path.Join(sub, "charts"), bud) },
			})
		case strings.HasSuffix(e.Name(), ".tgz"):
			b, err := fs.ReadFile(fsys, p)
			if err != nil {
				return nil, err
			}
			files, err := untar(b, bud)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", e.Name(), err)
			}
			out = append(out, tgzSource(e.Name(), files, "", bud))
		}
	}
	return out, nil
}

// untar reads a chart archive into memory: path -> bytes, with the archive's single top-level
// directory kept in the path.
func untar(b []byte, bud *budget) (map[string][]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	files := map[string][]byte{}
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		if err := bud.entry(h); err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg {
			continue
		}
		body, err := bud.read(tr)
		if err != nil {
			return nil, err
		}
		files[path.Clean(h.Name)] = body
	}
}

// tgzSource is a subchart inside an in-memory archive. root is "" for the archive itself, whose
// chart is its single top-level directory.
func tgzSource(name string, files map[string][]byte, root string, bud *budget) subchartSource {
	if root == "" {
		for p := range files {
			if top, _, ok := strings.Cut(p, "/"); ok && strings.HasSuffix(p, top+"/Chart.yaml") && strings.Count(p, "/") == 1 {
				root = top
				break
			}
		}
	}
	return subchartSource{
		name: name,
		read: func(n string) ([]byte, error) {
			b, ok := files[path.Join(root, n)]
			if !ok {
				return nil, fs.ErrNotExist
			}
			return b, nil
		},
		list: func() ([]subchartSource, error) {
			prefix := path.Join(root, "charts") + "/"
			seen := map[string]bool{}
			var names []string
			for p := range files {
				rest, ok := strings.CutPrefix(p, prefix)
				if !ok {
					continue
				}
				first, _, _ := strings.Cut(rest, "/")
				if !seen[first] {
					seen[first] = true
					names = append(names, first)
				}
			}
			sort.Strings(names)
			var out []subchartSource
			for _, n := range names {
				if strings.HasSuffix(n, ".tgz") {
					inner, err := untar(files[prefix+n], bud)
					if err != nil {
						return nil, fmt.Errorf("%s: %w", n, err)
					}
					out = append(out, tgzSource(n, inner, "", bud))
					continue
				}
				if _, ok := files[prefix+n+"/Chart.yaml"]; ok {
					out = append(out, tgzSource(n, files, prefix+n, bud))
				}
			}
			return out, nil
		},
	}
}
