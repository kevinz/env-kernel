// fake-exporter is a demo-only synthetic Prometheus metric exporter.
// It does NOT measure real payment traffic; it derives payment_error_rate
// from the simulated config file (or an optional override file to simulate
// "config rolled back, metric still unhealthy").
package main

import (
	"flag"
	"fmt"
	"log"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
)

func readErrorRate(configPath, overridePath string) float64 {
	if overridePath != "" {
		if raw, err := os.ReadFile(overridePath); err == nil {
			s := strings.TrimSpace(string(raw))
			if v, err := strconv.ParseFloat(s, 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) {
				return v
			}
		}
	}
	if data, err := os.ReadFile(configPath); err == nil {
		if strings.Contains(string(data), "feature_flag: stable") {
			return 0.01
		}
	}
	return 0.20
}

func main() {
	addr := flag.String("addr", ":9100", "HTTP listen address")
	configPath := flag.String("config", "/data/payment-config/config/payment.yaml", "path to simulated config file")
	overridePath := flag.String("override", "/data/override-error-rate", "optional override file containing a float error rate")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, _ *http.Request) {
		v := readErrorRate(*configPath, *overridePath)
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = fmt.Fprintf(w,
			"# HELP payment_error_rate Demo-only synthetic payment error rate from fake-exporter.\n"+
				"# TYPE payment_error_rate gauge\n"+
				"payment_error_rate{service=\"payment\"} %g\n", v)
	})
	log.Printf("fake-exporter (demo synthetic metrics) listening addr=%s config=%s override=%s", *addr, *configPath, *overridePath)
	if err := http.ListenAndServe(*addr, mux); err != nil {
		log.Fatalf("listen: %v", err)
	}
}
