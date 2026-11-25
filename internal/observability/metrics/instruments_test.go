package metrics_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/aholstenson/kvarn/internal/observability/metrics"
)

var _ = Describe("RecordBootPhase", func() {
	It("records the phase with its project, kind and phase labels", func() {
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		DeferCleanup(func() { _ = provider.Shutdown(context.Background()) })

		ins, err := metrics.NewInstruments(provider.Meter("test"), nil, nil)
		Expect(err).NotTo(HaveOccurred())
		ins.RecordBootPhase(context.Background(), "web", "start", "dependencies", 25.5)

		var rm metricdata.ResourceMetrics
		Expect(reader.Collect(context.Background(), &rm)).To(Succeed())
		var found *metricdata.Histogram[float64]
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name == "kvarn.sandbox.boot_phase_seconds" {
					h := m.Data.(metricdata.Histogram[float64])
					found = &h
				}
			}
		}
		Expect(found).NotTo(BeNil())
		Expect(found.DataPoints).To(HaveLen(1))
		dp := found.DataPoints[0]
		Expect(dp.Sum).To(Equal(25.5))
		Expect(dp.Attributes.ToSlice()).To(ConsistOf(
			attribute.String("project", "web"),
			attribute.String("kind", "start"),
			attribute.String("phase", "dependencies"),
		))
	})

	It("does nothing on nil instruments", func() {
		var ins *metrics.Instruments
		Expect(func() { ins.RecordBootPhase(context.Background(), "web", "start", "clone", 1) }).NotTo(Panic())
	})
})
