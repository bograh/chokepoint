package report

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"html/template"
	"io"
	"os"
	"strings"
	"time"

	"github.com/bograh/chokepoint/internal/analyze"
)

//go:embed report.html.tmpl
var htmlTemplate string

//go:embed report.js
var reportJS string

var tmpl = template.Must(template.New("report").Funcs(template.FuncMap{
	"upper": strings.ToUpper,
	"dur":   func(d time.Duration) string { return d.Round(time.Second).String() },
	"pct":   func(v float64) string { return fmt.Sprintf("%.0f", v*100) },
}).Parse(htmlTemplate))

type htmlData struct {
	R    *Report
	A    analyze.Analysis
	Data template.JS
	JS   template.JS
}

// WriteHTML renders the report as a single self-contained HTML file.
func (r *Report) WriteHTML(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := r.RenderHTML(f); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// RenderHTML writes the HTML report to w.
func (r *Report) RenderHTML(w io.Writer) error {
	// json.Marshal escapes <, > and & so the payload cannot close the script tag.
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return tmpl.Execute(w, htmlData{R: r, A: r.Analysis, Data: template.JS(data), JS: template.JS(reportJS)})
}
