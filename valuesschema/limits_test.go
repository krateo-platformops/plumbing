package valuesschema

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
)

type tarFile struct {
	name string
	body []byte
	typ  byte
}

func packChart(t *testing.T, files ...tarFile) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		if f.typ == 0 {
			f.typ = tar.TypeReg
		}
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Typeflag: f.typ, Mode: 0o644, Size: int64(len(f.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func namedChart(name string) []byte { return []byte("name: " + name + "\nversion: 1.0.0\n") }

// withCharts is a chart directory with the given archives under charts/.
func withCharts(charts map[string][]byte) fstest.MapFS {
	m := fstest.MapFS{"Chart.yaml": {Data: namedChart("parent")}}
	for name, b := range charts {
		m["charts/"+name] = &fstest.MapFile{Data: b}
	}
	return m
}

// nestedArchives is an archive holding a chart that holds an archive, levels deep.
func nestedArchives(t *testing.T, levels int) []byte {
	t.Helper()
	var inner []byte
	for i := levels; i > 0; i-- {
		name := fmt.Sprintf("c%d", i)
		files := []tarFile{{name: name + "/Chart.yaml", body: namedChart(name)}}
		if inner != nil {
			files = append(files, tarFile{name: name + "/charts/inner.tgz", body: inner})
		}
		inner = packChart(t, files...)
	}
	return inner
}

func nestedDirectories(levels int) fstest.MapFS {
	m := fstest.MapFS{"Chart.yaml": {Data: namedChart("parent")}}
	dir := ""
	for i := 1; i <= levels; i++ {
		dir += fmt.Sprintf("charts/c%d/", i)
		m[dir+"Chart.yaml"] = &fstest.MapFile{Data: namedChart(fmt.Sprintf("c%d", i))}
	}
	return m
}

func TestSubchartLimits(t *testing.T) {
	sized := limits{totalBytes: 1000, fileBytes: 600, entries: 10, depth: 3}
	deep := limits{totalBytes: 1 << 20, fileBytes: 1 << 20, entries: 100, depth: 3}
	sub := func(name string, more ...tarFile) []byte {
		return packChart(t, append([]tarFile{{name: name + "/Chart.yaml", body: namedChart(name)}}, more...)...)
	}
	file := func(name string, n int) tarFile { return tarFile{name: name, body: bytes.Repeat([]byte("#"), n)} }
	dirs := func(n int) []tarFile {
		var out []tarFile
		for i := range n {
			out = append(out, tarFile{name: fmt.Sprintf("a/d%d/", i), typ: tar.TypeDir})
		}
		return out
	}
	outer := packChart(t,
		tarFile{name: "o/Chart.yaml", body: namedChart("o")}, file("o/x", 500),
		tarFile{name: "o/charts/a.tgz", body: sub("a", file("a/x", 500))})

	for _, tc := range []struct {
		name string
		fsys fstest.MapFS
		l    limits
		want string // part of the error; "" means the chart is read
	}{
		{"within every limit", withCharts(map[string][]byte{"a.tgz": sub("a", file("a/x", 600), file("a/y", 300))}), sized, ""},
		{"one file too large", withCharts(map[string][]byte{"a.tgz": sub("a", file("a/x", 601))}), sized, "a/x is larger than 600 bytes"},
		{"one archive too large in all", withCharts(map[string][]byte{"a.tgz": sub("a", file("a/x", 600), file("a/y", 600))}), sized, "unpack to more than 1000 bytes"},
		{"two archives too large only together", withCharts(map[string][]byte{"a.tgz": sub("a", file("a/x", 600)), "b.tgz": sub("b", file("b/x", 600))}), sized, "unpack to more than 1000 bytes"},
		{"an archive in an archive, too large only together", withCharts(map[string][]byte{"o.tgz": outer}), sized, "unpack to more than 1000 bytes"},
		{"too many entries, only one a file", withCharts(map[string][]byte{"a.tgz": sub("a", dirs(10)...)}), sized, "more than 10 entries"},
		{"too many entries only together", withCharts(map[string][]byte{"a.tgz": sub("a", dirs(5)...), "b.tgz": sub("b", dirs(5)...)}), sized, "more than 10 entries"},
		{"the longest name", withCharts(map[string][]byte{"a.tgz": sub("a", file("a/"+strings.Repeat("n", 4094), 1))}), sized, ""},
		{"a name too long", withCharts(map[string][]byte{"a.tgz": sub("a", file("a/"+strings.Repeat("n", 4095), 1))}), sized, "a name of 4097 bytes"},
		{"archives nested as deep as allowed", withCharts(map[string][]byte{"c.tgz": nestedArchives(t, 3)}), deep, ""},
		{"archives nested too deep", withCharts(map[string][]byte{"c.tgz": nestedArchives(t, 4)}), deep, "more than 3 levels deep"},
		{"directories nested as deep as allowed", nestedDirectories(3), deep, ""},
		{"directories nested too deep", nestedDirectories(4), deep, "more than 3 levels deep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadChartWithin(tc.fsys, ".", tc.l)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("error = %v, want one with %q", err, tc.want)
			}
		})
	}
}

// Infer applies helm's limits.
func TestInferAppliesHelmsLimits(t *testing.T) {
	if want := (limits{totalBytes: 300 << 20, fileBytes: 5 << 20, entries: 50_000, depth: 30}); helmLimits != want {
		t.Fatalf("helmLimits = %+v, want helm's %+v", helmLimits, want)
	}
	archive := func(n int) fstest.MapFS {
		return withCharts(map[string][]byte{"a.tgz": packChart(t, tarFile{name: "a/Chart.yaml", body: namedChart("a")}, tarFile{name: "a/x", body: make([]byte, n)})})
	}
	if _, err := Infer(archive(5<<20), "."); err != nil {
		t.Fatalf("a file of exactly the limit is refused: %v", err)
	}
	if _, err := Infer(archive(5<<20+1), "."); err == nil || !strings.Contains(err.Error(), "a/x is larger than") {
		t.Fatalf("error = %v, want a refusal of a/x", err)
	}
}
