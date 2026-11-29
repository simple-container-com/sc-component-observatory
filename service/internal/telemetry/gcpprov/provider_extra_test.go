// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcpprov

import (
	"context"
	"errors"
	"testing"
	"time"

	"cloud.google.com/go/run/apiv2/runpb"

	"github.com/simple-container-com/sc-component-observatory/service/internal/registry"
	"github.com/simple-container-com/sc-component-observatory/service/internal/telemetry"
)

func TestWorkloads_ListsEachLocationOnceAndEachServiceOnce(t *testing.T) {
	const name = "projects/proj/locations/europe-west1/services/svc--staging"
	fake := &fakeRun{services: []*runpb.Service{{Name: name}}}
	sources := append(runSources(), registry.TelemetrySource{
		Kind: registry.KindGCPLogging, Ref: registry.GCPResourceCloudRun,
		Dims: map[string]string{"service_name": "svc", "match": "prefix"},
	})
	ws, err := newTestProvider(nil, nil, fake).Workloads(context.Background(), telemetry.WorkloadQuery{Sources: sources})
	if err != nil {
		t.Fatal(err)
	}
	if len(fake.parents) != 1 {
		t.Fatalf("ListServices called %d times for one location: %v", len(fake.parents), fake.parents)
	}
	if len(ws) != 1 {
		t.Fatalf("one service matched by two handles must be reported once, got %+v", ws)
	}
}

func TestCapabilities_DoesNotAdvertiseWorkloads(t *testing.T) {
	c := newTestProvider(nil, nil, nil).Capabilities()
	if !c.Logs || !c.Metrics || c.Workloads {
		t.Fatalf("capabilities = %+v; workloads serve Cloud Run only and no route reads them", c)
	}
}

type closingLogs struct {
	fakeLogs
	closed int
}

func (c *closingLogs) Close() error { c.closed++; return errors.New("boom") }

func TestClose_ClosesOpenedClients(t *testing.T) {
	l := &closingLogs{}
	p := newTestProvider(l, nil, nil)
	if err := p.Close(); err != nil {
		t.Fatalf("nothing opened yet, close = %v", err)
	}
	if err := p.Health(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := p.Close(); err == nil || l.closed != 1 {
		t.Fatalf("close err=%v closed=%d", err, l.closed)
	}
}

func TestChoosePeriod_RoundsAnExplicitPeriodUp(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{
		30 * time.Second: time.Minute,
		70 * time.Second: 2 * time.Minute,
		90 * time.Second: 2 * time.Minute,
		2 * time.Minute:  2 * time.Minute,
	} {
		if got := choosePeriod(t0, t0.Add(time.Hour), in); got != want {
			t.Errorf("choosePeriod(%s) = %s, want %s", in, got, want)
		}
	}
}
