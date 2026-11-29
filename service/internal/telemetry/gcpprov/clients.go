// SPDX-License-Identifier: MIT
// Copyright (c) Simple Container

package gcpprov

import (
	"context"
	"errors"

	logging "cloud.google.com/go/logging/apiv2"
	"cloud.google.com/go/logging/apiv2/loggingpb"
	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	run "cloud.google.com/go/run/apiv2"
	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/api/iterator"
	"google.golang.org/protobuf/proto"
)

// logsAPI returns ONE page of entries and the token for the next.
type logsAPI interface {
	ListLogEntries(ctx context.Context, req *loggingpb.ListLogEntriesRequest) ([]*loggingpb.LogEntry, string, error)
}

// metricsAPI returns every series the (aggregated) request matches.
type metricsAPI interface {
	ListTimeSeries(ctx context.Context, req *monitoringpb.ListTimeSeriesRequest) ([]*monitoringpb.TimeSeries, error)
}

// runAPI lists Cloud Run services in a location and revisions of one
// service.
type runAPI interface {
	ListServices(ctx context.Context, parent string) ([]*runpb.Service, error)
	ListRevisions(ctx context.Context, service string) ([]*runpb.Revision, error)
}

type loggingAdapter struct{ c *logging.Client }

func newLoggingAdapter(ctx context.Context) (logsAPI, error) {
	c, err := logging.NewClient(ctx)
	if err != nil {
		return nil, err
	}
	return &loggingAdapter{c: c}, nil
}

func (a *loggingAdapter) Close() error { return a.c.Close() }

func (a *loggingAdapter) ListLogEntries(ctx context.Context, req *loggingpb.ListLogEntriesRequest) ([]*loggingpb.LogEntry, string, error) {
	r := proto.Clone(req).(*loggingpb.ListLogEntriesRequest)
	token, size := r.GetPageToken(), int(r.GetPageSize())
	r.PageToken = ""
	var out []*loggingpb.LogEntry
	next, err := iterator.NewPager(a.c.ListLogEntries(ctx, r), size, token).NextPage(&out)
	return out, next, err
}

type monitoringAdapter struct{ c *monitoring.MetricClient }

func newMonitoringAdapter(ctx context.Context) (metricsAPI, error) {
	c, err := monitoring.NewMetricClient(ctx)
	if err != nil {
		return nil, err
	}
	return &monitoringAdapter{c: c}, nil
}

func (a *monitoringAdapter) Close() error { return a.c.Close() }

func (a *monitoringAdapter) ListTimeSeries(ctx context.Context, req *monitoringpb.ListTimeSeriesRequest) ([]*monitoringpb.TimeSeries, error) {
	it := a.c.ListTimeSeries(ctx, req)
	var out []*monitoringpb.TimeSeries
	for {
		ts, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, ts)
	}
}

type runAdapter struct {
	services  *run.ServicesClient
	revisions *run.RevisionsClient
}

func newRunAdapter(ctx context.Context) (runAPI, error) {
	s, err := run.NewServicesClient(ctx)
	if err != nil {
		return nil, err
	}
	r, err := run.NewRevisionsClient(ctx)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	return &runAdapter{services: s, revisions: r}, nil
}

func (a *runAdapter) Close() error {
	return errors.Join(a.services.Close(), a.revisions.Close())
}

func (a *runAdapter) ListServices(ctx context.Context, parent string) ([]*runpb.Service, error) {
	it := a.services.ListServices(ctx, &runpb.ListServicesRequest{Parent: parent})
	var out []*runpb.Service
	for {
		s, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
}

func (a *runAdapter) ListRevisions(ctx context.Context, service string) ([]*runpb.Revision, error) {
	it := a.revisions.ListRevisions(ctx, &runpb.ListRevisionsRequest{Parent: service})
	var out []*runpb.Revision
	for {
		r, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
}
