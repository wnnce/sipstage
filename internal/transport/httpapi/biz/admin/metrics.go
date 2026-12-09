package admin

import (
	"fmt"
	"io"
)

// metricWriter writes samples labelled with the region.
type metricWriter struct {
	w      io.Writer
	region string
}

func (m metricWriter) header(name, help, kind string) {
	_, _ = fmt.Fprintf(m.w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

func (m metricWriter) sample(name, labels string, v float64) {
	_, _ = fmt.Fprintf(m.w, "%s{region=%q%s} %g\n", name, m.region, labels, v)
}

func (m metricWriter) gauge(name, help string, v float64) {
	m.header(name, help, "gauge")
	m.sample(name, "", v)
}

func (m metricWriter) counter(name, help string, v float64) {
	m.header(name, help, "counter")
	m.sample(name, "", v)
}
