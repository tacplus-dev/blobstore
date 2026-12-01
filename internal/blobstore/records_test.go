package blobstore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	wrapperToken "github.com/tacplus-dev/blobstore/tacplus/chassis/token"
	query_gc "github.com/tacplus-dev/blobstore/tacplus/s2sm/grpc/clients/vservices/query"
	blobstore_pb "github.com/tacplus-dev/blobstore/tacplus/types/services/blobstore"
	query_pb "github.com/tacplus-dev/blobstore/tacplus/types/vservices/query"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
)

// These tests drive recordStore — the real Records — through the GENERATED
// RecordMap client, over gRPC, against fakeStratum: an in-memory stand-in for
// stratum's write surface that answers the way the 2.5 contract says the store
// does (tacplus docs/RECORD_EVENT_MODEL.md, "Write surface, durability and
// Watch"). The service-level tests use fakeRecords instead; these are what show
// the rows reach the store through its write surface and nothing else.

// fakeStratum is stratum's write surface, Get and Watch<T>Changes over a map.
//
// IT IS ROUTED AS THE TENANT-OWNED STORE IS (tacplus-dev/tacplus#207): every
// call names its target_tenant, a row is kept and found only under the tenant
// it was written to, and a written row whose namespace is not
// /tenants/<target_tenant> is refused PERMISSION_DENIED. routed is every
// target_tenant a call named, in order, so a test can see that none went
// anywhere else.
type fakeStratum struct {
	query_pb.UnimplementedRecordMapServer

	mu       sync.Mutex
	rows     map[string]proto.Message // "<tenant>|<record type>/<key>"
	revision int64
	watchers map[string][]chan fakeChange // "<tenant>|<record type>"
	routed   []string

	// calls is every request the store received, in order: its method and the
	// trace_id it carried, so a test can see that a handler's trace reached
	// each call it caused.
	calls []fakeCall

	// queries is the standing queries: their rows, matched when opened.
	queries map[string][]proto.Message
	queryN  int

	// redoDown is the redo service unreachable: stratum refuses every write
	// with UNAVAILABLE and still serves reads from memory.
	redoDown bool
}

type fakeChange struct {
	kind     query_pb.RecordChangeType
	row      proto.Message
	revision int64
}

type fakeWrite int

const (
	fakePut fakeWrite = iota
	fakeInsertIfAbsent
	fakeReplaceIfUnchanged
)

// fakeCall is one request the store received.
type fakeCall struct {
	method string // the RPC's name, without its service
	trace  string
}

func newFakeStratum() *fakeStratum {
	return &fakeStratum{
		rows:     map[string]proto.Message{},
		watchers: map[string][]chan fakeChange{},
		queries:  map[string][]proto.Message{},
	}
}

// saw records a request: every request type of the plane carries trace_id.
func (f *fakeStratum) saw(fullMethod string, req any) {
	tr, _ := req.(interface{ GetTraceId() string })
	f.mu.Lock()
	defer f.mu.Unlock()
	call := fakeCall{method: fullMethod[strings.LastIndexByte(fullMethod, '/')+1:]}
	if tr != nil {
		call.trace = tr.GetTraceId()
	}
	f.calls = append(f.calls, call)
}

// takeCalls returns the requests received so far and forgets them.
func (f *fakeStratum) takeCalls() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls
	f.calls = nil
	return calls
}

// seed stores a row as if an earlier write had, without a call.
func (f *fakeStratum) seed(tenant, typ, key string, row proto.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revision++
	f.rows[tenant+"|"+typ+"/"+key] = proto.Clone(row)
}

// tracedStream records a streaming call's request as the handler reads it.
type tracedStream struct {
	grpc.ServerStream
	fake   *fakeStratum
	method string
}

func (s *tracedStream) RecvMsg(m any) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	s.fake.saw(s.method, m)
	return nil
}

// openQuery opens a standing query over the rows of typ in tenant that keep
// matches.
func (f *fakeStratum) openQuery(tenant, typ string, keep func(proto.Message) bool) *query_pb.QueryHandle {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routed = append(f.routed, tenant)
	var rows []proto.Message
	for id, row := range f.rows {
		if strings.HasPrefix(id, tenant+"|"+typ+"/") && keep(row) {
			rows = append(rows, proto.Clone(row))
		}
	}
	sort.Slice(rows, func(i, j int) bool { return keyOf(rows[i]) < keyOf(rows[j]) })
	f.queryN++
	id := fmt.Sprintf("q%d", f.queryN)
	f.queries[id] = rows
	return &query_pb.QueryHandle{QueryId: id, TargetTenant: tenant}
}

// pullQuery answers ONE ROW A PAGE, so a list of n rows is n pages and the
// caller's paging is exercised. The page token is the next row's index.
func (f *fakeStratum) pullQuery(queryID, token string) (proto.Message, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rows, ok := f.queries[queryID]
	if !ok {
		return nil, "", status.Errorf(codes.NotFound, "no query %s", queryID)
	}
	i := 0
	if token != "" {
		if _, err := fmt.Sscan(token, &i); err != nil {
			return nil, "", status.Errorf(codes.InvalidArgument, "page token %q", token)
		}
	}
	if i >= len(rows) {
		return nil, "", nil
	}
	next := ""
	if i+1 < len(rows) {
		next = fmt.Sprint(i + 1)
	}
	return rows[i], next, nil
}

func (f *fakeStratum) closeQuery(queryID string) (*query_pb.QueryStats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	rows, ok := f.queries[queryID]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "no query %s", queryID)
	}
	delete(f.queries, queryID)
	return &query_pb.QueryStats{QueryId: queryID, Size: int64(len(rows))}, nil
}

func (f *fakeStratum) CreateBlobQuery(_ context.Context, req *query_pb.OpenBlobQueryRequest) (*query_pb.QueryHandle, error) {
	filter := req.GetFilter()
	return f.openQuery(req.GetTargetTenant(), "blobstore.Blob", func(m proto.Message) bool {
		return filter.Group == nil || m.(*blobstore_pb.Blob).GetGroup() == filter.GetGroup()
	}), nil
}

func (f *fakeStratum) ListBlob(_ context.Context, req *query_pb.PullBlobRequest) (*query_pb.PullBlobResponse, error) {
	row, next, err := f.pullQuery(req.GetQueryId(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	resp := &query_pb.PullBlobResponse{NextPageToken: next}
	if row != nil {
		resp.Items = []*blobstore_pb.Blob{row.(*blobstore_pb.Blob)}
	}
	return resp, nil
}

func (f *fakeStratum) DeleteBlobQuery(_ context.Context, req *query_pb.QueryHandle) (*query_pb.QueryStats, error) {
	return f.closeQuery(req.GetQueryId())
}

func (f *fakeStratum) CreateBlobLinkQuery(_ context.Context, req *query_pb.OpenBlobLinkQueryRequest) (*query_pb.QueryHandle, error) {
	filter := req.GetFilter()
	return f.openQuery(req.GetTargetTenant(), "blobstore.BlobLink", func(m proto.Message) bool {
		l := m.(*blobstore_pb.BlobLink)
		return (filter.BlobId == nil || l.GetBlobId() == filter.GetBlobId()) &&
			(filter.Namespace == nil || l.GetNamespace() == filter.GetNamespace())
	}), nil
}

func (f *fakeStratum) ListBlobLink(_ context.Context, req *query_pb.PullBlobLinkRequest) (*query_pb.PullBlobLinkResponse, error) {
	row, next, err := f.pullQuery(req.GetQueryId(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	resp := &query_pb.PullBlobLinkResponse{NextPageToken: next}
	if row != nil {
		resp.Items = []*blobstore_pb.BlobLink{row.(*blobstore_pb.BlobLink)}
	}
	return resp, nil
}

func (f *fakeStratum) CreateUploadSessionQuery(_ context.Context, req *query_pb.OpenUploadSessionQueryRequest) (*query_pb.QueryHandle, error) {
	filter := req.GetFilter()
	return f.openQuery(req.GetTargetTenant(), "blobstore.UploadSession", func(m proto.Message) bool {
		exp := m.(*blobstore_pb.UploadSession).GetExpiresMs()
		return (filter.ExpiresMsFrom == nil || exp >= filter.GetExpiresMsFrom()) &&
			(filter.ExpiresMsTo == nil || exp <= filter.GetExpiresMsTo())
	}), nil
}

func (f *fakeStratum) ListUploadSession(_ context.Context, req *query_pb.PullUploadSessionRequest) (*query_pb.PullUploadSessionResponse, error) {
	row, next, err := f.pullQuery(req.GetQueryId(), req.GetPageToken())
	if err != nil {
		return nil, err
	}
	resp := &query_pb.PullUploadSessionResponse{NextPageToken: next}
	if row != nil {
		resp.Items = []*blobstore_pb.UploadSession{row.(*blobstore_pb.UploadSession)}
	}
	return resp, nil
}

func (f *fakeStratum) DeleteUploadSessionQuery(_ context.Context, req *query_pb.QueryHandle) (*query_pb.QueryStats, error) {
	return f.closeQuery(req.GetQueryId())
}

func (f *fakeStratum) DeleteBlobLinkQuery(_ context.Context, req *query_pb.QueryHandle) (*query_pb.QueryStats, error) {
	return f.closeQuery(req.GetQueryId())
}

func (f *fakeStratum) get(tenant, typ, key string) (proto.Message, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routed = append(f.routed, tenant)
	row, ok := f.rows[tenant+"|"+typ+"/"+key]
	if !ok {
		return nil, 0, status.Errorf(codes.NotFound, "%s %s not found", typ, key)
	}
	return proto.Clone(row), f.revision, nil
}

func (f *fakeStratum) write(tenant, typ, key string, op fakeWrite, row, expected proto.Message) (*query_pb.RecordWriteResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.routed = append(f.routed, tenant)
	if ns := row.(namespaced).GetNamespace(); !inNamespace(tenantNS(tenant), ns) {
		return nil, status.Errorf(codes.PermissionDenied, "row of %q is not in tenant %q", ns, tenant)
	}
	if f.redoDown {
		return nil, status.Error(codes.Unavailable, "redo is unreachable: writes are refused")
	}
	id := tenant + "|" + typ + "/" + key
	stored, present := f.rows[id]
	kind := query_pb.RecordChangeType_RECORD_CHANGE_TYPE_MODIFY
	switch op {
	case fakeInsertIfAbsent:
		if present {
			return nil, status.Errorf(codes.AlreadyExists, "%s already exists", id)
		}
		kind = query_pb.RecordChangeType_RECORD_CHANGE_TYPE_ADD
	case fakeReplaceIfUnchanged:
		if !present {
			return nil, status.Errorf(codes.NotFound, "%s not found", id)
		}
		if !proto.Equal(stored, expected) {
			return nil, status.Errorf(codes.Aborted, "%s changed underneath", id)
		}
	case fakePut:
		if !present {
			kind = query_pb.RecordChangeType_RECORD_CHANGE_TYPE_ADD
		}
	}
	f.revision++
	f.rows[id] = proto.Clone(row)
	for _, w := range f.watchers[tenant+"|"+typ] {
		w <- fakeChange{kind: kind, row: proto.Clone(row), revision: f.revision}
	}
	return &query_pb.RecordWriteResult{Revision: f.revision, Durability: query_pb.RecordDurability_RECORD_DURABILITY_LOCAL}, nil
}

// watch sends the snapshot of one record type, snapshot_done, then every write
// until the caller goes away: the generated WATCH collection shape.
func watchFake[E any](f *fakeStratum, tenant, typ string, stream grpc.ServerStreamingServer[E],
	snapshot func(proto.Message) *E, done func(int64) *E, delta func(fakeChange) *E,
) error {
	ch := make(chan fakeChange, 16)
	f.mu.Lock()
	f.routed = append(f.routed, tenant)
	var rows []proto.Message
	for id, row := range f.rows {
		if strings.HasPrefix(id, tenant+"|"+typ+"/") {
			rows = append(rows, proto.Clone(row))
		}
	}
	revision := f.revision
	f.watchers[tenant+"|"+typ] = append(f.watchers[tenant+"|"+typ], ch)
	f.mu.Unlock()

	for _, row := range rows {
		if err := stream.Send(snapshot(row)); err != nil {
			return err
		}
	}
	if err := stream.Send(done(revision)); err != nil {
		return err
	}
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case c := <-ch:
			if err := stream.Send(delta(c)); err != nil {
				return err
			}
		}
	}
}

func (f *fakeStratum) GetBlob(_ context.Context, req *query_pb.GetBlobRequest) (*query_pb.GetBlobResponse, error) {
	row, rev, err := f.get(req.GetTargetTenant(), "blobstore.Blob", req.GetBlobId())
	if err != nil {
		return nil, err
	}
	return &query_pb.GetBlobResponse{Item: row.(*blobstore_pb.Blob), Revision: rev}, nil
}

func (f *fakeStratum) PutBlob(_ context.Context, req *query_pb.PutBlobRequest) (*query_pb.RecordWriteResult, error) {
	return f.write(req.GetTargetTenant(), "blobstore.Blob", req.GetItem().GetBlobId(), fakePut, req.GetItem(), nil)
}

func (f *fakeStratum) InsertIfAbsentBlob(_ context.Context, req *query_pb.InsertIfAbsentBlobRequest) (*query_pb.RecordWriteResult, error) {
	return f.write(req.GetTargetTenant(), "blobstore.Blob", req.GetItem().GetBlobId(), fakeInsertIfAbsent, req.GetItem(), nil)
}

func (f *fakeStratum) ReplaceIfUnchangedBlob(_ context.Context, req *query_pb.ReplaceIfUnchangedBlobRequest) (*query_pb.RecordWriteResult, error) {
	return f.write(req.GetTargetTenant(), "blobstore.Blob", req.GetItem().GetBlobId(), fakeReplaceIfUnchanged, req.GetItem(), req.GetExpectedItem())
}

func (f *fakeStratum) WatchBlobChanges(req *query_pb.WatchBlobChangesRequest, stream grpc.ServerStreamingServer[query_pb.BlobWatchEvent]) error {
	return watchFake(f, req.GetTargetTenant(), "blobstore.Blob", stream,
		func(m proto.Message) *query_pb.BlobWatchEvent {
			return &query_pb.BlobWatchEvent{Event: &query_pb.BlobWatchEvent_SnapshotItem{SnapshotItem: m.(*blobstore_pb.Blob)}}
		},
		func(rev int64) *query_pb.BlobWatchEvent {
			return &query_pb.BlobWatchEvent{Event: &query_pb.BlobWatchEvent_SnapshotDone{SnapshotDone: rev}}
		},
		func(c fakeChange) *query_pb.BlobWatchEvent {
			return &query_pb.BlobWatchEvent{Event: &query_pb.BlobWatchEvent_Delta{Delta: &query_pb.BlobWatchChange{
				Type: c.kind, Item: c.row.(*blobstore_pb.Blob), Revision: c.revision,
			}}}
		})
}

func (f *fakeStratum) GetUploadSession(_ context.Context, req *query_pb.GetUploadSessionRequest) (*query_pb.GetUploadSessionResponse, error) {
	row, rev, err := f.get(req.GetTargetTenant(), "blobstore.UploadSession", req.GetUploadId())
	if err != nil {
		return nil, err
	}
	return &query_pb.GetUploadSessionResponse{Item: row.(*blobstore_pb.UploadSession), Revision: rev}, nil
}

func (f *fakeStratum) PutUploadSession(_ context.Context, req *query_pb.PutUploadSessionRequest) (*query_pb.RecordWriteResult, error) {
	return f.write(req.GetTargetTenant(), "blobstore.UploadSession", req.GetItem().GetUploadId(), fakePut, req.GetItem(), nil)
}

func (f *fakeStratum) InsertIfAbsentUploadSession(_ context.Context, req *query_pb.InsertIfAbsentUploadSessionRequest) (*query_pb.RecordWriteResult, error) {
	return f.write(req.GetTargetTenant(), "blobstore.UploadSession", req.GetItem().GetUploadId(), fakeInsertIfAbsent, req.GetItem(), nil)
}

func (f *fakeStratum) ReplaceIfUnchangedUploadSession(_ context.Context, req *query_pb.ReplaceIfUnchangedUploadSessionRequest) (*query_pb.RecordWriteResult, error) {
	return f.write(req.GetTargetTenant(), "blobstore.UploadSession", req.GetItem().GetUploadId(), fakeReplaceIfUnchanged, req.GetItem(), req.GetExpectedItem())
}

func (f *fakeStratum) WatchUploadSessionChanges(req *query_pb.WatchUploadSessionChangesRequest, stream grpc.ServerStreamingServer[query_pb.UploadSessionWatchEvent]) error {
	return watchFake(f, req.GetTargetTenant(), "blobstore.UploadSession", stream,
		func(m proto.Message) *query_pb.UploadSessionWatchEvent {
			return &query_pb.UploadSessionWatchEvent{Event: &query_pb.UploadSessionWatchEvent_SnapshotItem{SnapshotItem: m.(*blobstore_pb.UploadSession)}}
		},
		func(rev int64) *query_pb.UploadSessionWatchEvent {
			return &query_pb.UploadSessionWatchEvent{Event: &query_pb.UploadSessionWatchEvent_SnapshotDone{SnapshotDone: rev}}
		},
		func(c fakeChange) *query_pb.UploadSessionWatchEvent {
			return &query_pb.UploadSessionWatchEvent{Event: &query_pb.UploadSessionWatchEvent_Delta{Delta: &query_pb.UploadSessionWatchChange{
				Type: c.kind, Item: c.row.(*blobstore_pb.UploadSession), Revision: c.revision,
			}}}
		})
}

func (f *fakeStratum) GetBlobLink(_ context.Context, req *query_pb.GetBlobLinkRequest) (*query_pb.GetBlobLinkResponse, error) {
	row, rev, err := f.get(req.GetTargetTenant(), "blobstore.BlobLink", req.GetTokenHash())
	if err != nil {
		return nil, err
	}
	return &query_pb.GetBlobLinkResponse{Item: row.(*blobstore_pb.BlobLink), Revision: rev}, nil
}

func (f *fakeStratum) PutBlobLink(_ context.Context, req *query_pb.PutBlobLinkRequest) (*query_pb.RecordWriteResult, error) {
	return f.write(req.GetTargetTenant(), "blobstore.BlobLink", req.GetItem().GetTokenHash(), fakePut, req.GetItem(), nil)
}

func (f *fakeStratum) InsertIfAbsentBlobLink(_ context.Context, req *query_pb.InsertIfAbsentBlobLinkRequest) (*query_pb.RecordWriteResult, error) {
	return f.write(req.GetTargetTenant(), "blobstore.BlobLink", req.GetItem().GetTokenHash(), fakeInsertIfAbsent, req.GetItem(), nil)
}

func (f *fakeStratum) ReplaceIfUnchangedBlobLink(_ context.Context, req *query_pb.ReplaceIfUnchangedBlobLinkRequest) (*query_pb.RecordWriteResult, error) {
	return f.write(req.GetTargetTenant(), "blobstore.BlobLink", req.GetItem().GetTokenHash(), fakeReplaceIfUnchanged, req.GetItem(), req.GetExpectedItem())
}

func (f *fakeStratum) WatchBlobLinkChanges(req *query_pb.WatchBlobLinkChangesRequest, stream grpc.ServerStreamingServer[query_pb.BlobLinkWatchEvent]) error {
	return watchFake(f, req.GetTargetTenant(), "blobstore.BlobLink", stream,
		func(m proto.Message) *query_pb.BlobLinkWatchEvent {
			return &query_pb.BlobLinkWatchEvent{Event: &query_pb.BlobLinkWatchEvent_SnapshotItem{SnapshotItem: m.(*blobstore_pb.BlobLink)}}
		},
		func(rev int64) *query_pb.BlobLinkWatchEvent {
			return &query_pb.BlobLinkWatchEvent{Event: &query_pb.BlobLinkWatchEvent_SnapshotDone{SnapshotDone: rev}}
		},
		func(c fakeChange) *query_pb.BlobLinkWatchEvent {
			return &query_pb.BlobLinkWatchEvent{Event: &query_pb.BlobLinkWatchEvent_Delta{Delta: &query_pb.BlobLinkWatchChange{
				Type: c.kind, Item: c.row.(*blobstore_pb.BlobLink), Revision: c.revision,
			}}}
		})
}

func (f *fakeStratum) GetBlobLinkStats(_ context.Context, req *query_pb.GetBlobLinkStatsRequest) (*query_pb.GetBlobLinkStatsResponse, error) {
	row, rev, err := f.get(req.GetTargetTenant(), "blobstore.BlobLinkStats", req.GetTokenHash())
	if err != nil {
		return nil, err
	}
	return &query_pb.GetBlobLinkStatsResponse{Item: row.(*blobstore_pb.BlobLinkStats), Revision: rev}, nil
}

func (f *fakeStratum) PutBlobLinkStats(_ context.Context, req *query_pb.PutBlobLinkStatsRequest) (*query_pb.RecordWriteResult, error) {
	return f.write(req.GetTargetTenant(), "blobstore.BlobLinkStats", req.GetItem().GetTokenHash(), fakePut, req.GetItem(), nil)
}

func (f *fakeStratum) InsertIfAbsentBlobLinkStats(_ context.Context, req *query_pb.InsertIfAbsentBlobLinkStatsRequest) (*query_pb.RecordWriteResult, error) {
	return f.write(req.GetTargetTenant(), "blobstore.BlobLinkStats", req.GetItem().GetTokenHash(), fakeInsertIfAbsent, req.GetItem(), nil)
}

func (f *fakeStratum) ReplaceIfUnchangedBlobLinkStats(_ context.Context, req *query_pb.ReplaceIfUnchangedBlobLinkStatsRequest) (*query_pb.RecordWriteResult, error) {
	return f.write(req.GetTargetTenant(), "blobstore.BlobLinkStats", req.GetItem().GetTokenHash(), fakeReplaceIfUnchanged, req.GetItem(), req.GetExpectedItem())
}

func (f *fakeStratum) WatchBlobLinkStatsChanges(req *query_pb.WatchBlobLinkStatsChangesRequest, stream grpc.ServerStreamingServer[query_pb.BlobLinkStatsWatchEvent]) error {
	return watchFake(f, req.GetTargetTenant(), "blobstore.BlobLinkStats", stream,
		func(m proto.Message) *query_pb.BlobLinkStatsWatchEvent {
			return &query_pb.BlobLinkStatsWatchEvent{Event: &query_pb.BlobLinkStatsWatchEvent_SnapshotItem{SnapshotItem: m.(*blobstore_pb.BlobLinkStats)}}
		},
		func(rev int64) *query_pb.BlobLinkStatsWatchEvent {
			return &query_pb.BlobLinkStatsWatchEvent{Event: &query_pb.BlobLinkStatsWatchEvent_SnapshotDone{SnapshotDone: rev}}
		},
		func(c fakeChange) *query_pb.BlobLinkStatsWatchEvent {
			return &query_pb.BlobLinkStatsWatchEvent{Event: &query_pb.BlobLinkStatsWatchEvent_Delta{Delta: &query_pb.BlobLinkStatsWatchChange{
				Type: c.kind, Item: c.row.(*blobstore_pb.BlobLinkStats), Revision: c.revision,
			}}}
		})
}

// waitWatching waits until a watch of typ in tenant is registered on the server,
// so a write made after it is a change and not part of the snapshot.
func (f *fakeStratum) waitWatching(t *testing.T, tenant, typ string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		n := len(f.watchers[tenant+"|"+typ])
		f.mu.Unlock()
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no watch of %s reached the store in 5s", typ)
		}
		time.Sleep(time.Millisecond)
	}
}

// newStratumRecords serves fakeStratum over an in-memory listener and returns the
// real recordStore on the generated client that dials it.
func newStratumRecords(t *testing.T) (*recordStore, *fakeStratum) {
	t.Helper()
	fake := newFakeStratum()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer(
		grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
			fake.saw(info.FullMethod, req)
			return handler(ctx, req)
		}),
		grpc.StreamInterceptor(func(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			return handler(srv, &tracedStream{ServerStream: ss, fake: fake, method: info.FullMethod})
		}),
	)
	query_pb.RegisterRecordMapServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("passthrough:///stratum",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dialling the fake stratum: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	own := ownToken(t, testNS, testTenant)
	client := query_gc.NewRecordMapClient(conn, func() (string, error) { return own, nil })
	return NewRecords(client, testNS).(*recordStore), fake
}

// ownToken is the instance's own service token as the generated client reads
// it: a service of the tenant whose namespace is namespace and whose tid claim
// is tid. The client reads its own tenant from it to stamp and check every
// route field (tacplus-dev/tacplus#284); the target verifies it, so here it is
// encoded but not signed. It expires, as every issued token does: since 2.7 the
// client carries each stream on a leg that ends at its token's exp (tacplus#322),
// so a token with none ends every watch before it opens.
func ownToken(t *testing.T, namespace, tid string) string {
	t.Helper()
	tok := wrapperToken.NewImmutableToken(nil).SetAlg("none").SetIssuer("kernel").
		SetSubType("service").SetSubject("blobstore").SetNamespace(namespace).SetTid(tid).
		SetExpiration(time.Now().Add(time.Hour).Unix())
	part := func(claims map[string]string) string {
		raw, err := json.Marshal(claims)
		if err != nil {
			t.Fatalf("encoding a token part: %v", err)
		}
		return base64.RawURLEncoding.EncodeToString(raw)
	}
	return part(tok.Proto().GetHeader()) + "." + part(tok.Proto().GetPayload()) + ".unsigned"
}

// recordCase is one record type's slice of the surface: insert one row, read it
// back by key, and the change that a watch of the type delivers.
type recordCase struct {
	name    string
	row     proto.Message
	changed proto.Message // row with one field changed, for the replace
	insert  func(context.Context, *recordStore, proto.Message) error
	replace func(ctx context.Context, r *recordStore, prev, next proto.Message) error
	read    func(context.Context, *recordStore) (proto.Message, error)
	watch   func(context.Context, *recordStore) (iter.Seq2[RecordChange[proto.Message], error], error)
}

// asChanges erases one record type's change feed to proto.Message, so the cases
// below share one assertion.
func asChanges[T any, P interface {
	*T
	proto.Message
}](seq iter.Seq2[RecordChange[T], error], err error) (iter.Seq2[RecordChange[proto.Message], error], error) {
	if err != nil {
		return nil, err
	}
	return func(yield func(RecordChange[proto.Message], error) bool) {
		for c, err := range seq {
			out := RecordChange[proto.Message]{Snapshot: c.Snapshot, Deleted: c.Deleted, Revision: c.Revision}
			if c.Row != nil {
				var row proto.Message = P(c.Row)
				out.Row = &row
			}
			if !yield(out, err) {
				return
			}
		}
	}, nil
}

func recordCases() []recordCase { return recordCasesFor(testTenant) }

// recordCasesFor is the cases with every call routed to tenant. The rows are
// testTenant's whatever tenant is, so another tenant's cases are calls routed to
// the wrong store.
func recordCasesFor(tenant string) []recordCase {
	hash := strings.Repeat("ab", 32)
	tokenHash := strings.Repeat("cd", 32)
	blob := &blobstore_pb.Blob{
		BlobId: BlobKey{Group: testGroup, Hash: hash}.String(), Group: testGroup, ContentHash: hash,
		SizeBytes: 9, ContentType: "application/pdf", CreatedMs: 1, OwnerPrincipal: "docmanager", Namespace: testNS,
	}
	deletedBlob := proto.Clone(blob).(*blobstore_pb.Blob)
	deletedBlob.Deleted = true
	session := &blobstore_pb.UploadSession{
		UploadId: tokenHash, Group: testGroup, ContentHash: hash, SizeBytes: 9, ContentType: "application/pdf",
		ReservedBytes: 9, State: blobstore_pb.UploadState_UPLOAD_STATE_PENDING, CreatedMs: 1, ExpiresMs: 2,
		OwnerPrincipal: "docmanager", Namespace: testNS,
	}
	settled := proto.Clone(session).(*blobstore_pb.UploadSession)
	settled.State = blobstore_pb.UploadState_UPLOAD_STATE_COMMITTED
	link := &blobstore_pb.BlobLink{
		TokenHash: tokenHash, BlobId: blob.GetBlobId(), Filename: "report.pdf", Policy: blobstore_pb.LinkPolicy_LINK_POLICY_BEARER,
		CreatedMs: 1, OwnerPrincipal: "docmanager", Namespace: testNS,
	}
	revoked := proto.Clone(link).(*blobstore_pb.BlobLink)
	revoked.RevokedMs = 5
	stats := &blobstore_pb.BlobLinkStats{
		TokenHash: tokenHash, Resolutions: 1, BytesServed: 9, LastResolvedMs: 1, OwnerPrincipal: "docmanager", Namespace: testNS,
	}
	more := proto.Clone(stats).(*blobstore_pb.BlobLinkStats)
	more.Resolutions = 2

	return []recordCase{
		{
			name: "Blob", row: blob, changed: deletedBlob,
			// A Blob row is Put, not inserted: see recordStore.PutBlob.
			insert: func(ctx context.Context, r *recordStore, m proto.Message) error {
				return r.PutBlob(ctx, tenant, m.(*blobstore_pb.Blob))
			},
			replace: func(ctx context.Context, r *recordStore, prev, next proto.Message) error {
				return r.ReplaceBlob(ctx, tenant, prev.(*blobstore_pb.Blob), next.(*blobstore_pb.Blob))
			},
			read: func(ctx context.Context, r *recordStore) (proto.Message, error) {
				return nilable(r.FetchBlob(ctx, tenant, blob.GetBlobId()))
			},
			watch: func(ctx context.Context, r *recordStore) (iter.Seq2[RecordChange[proto.Message], error], error) {
				return asChanges(r.WatchBlobs(ctx, tenant))
			},
		},
		{
			name: "UploadSession", row: session, changed: settled,
			insert: func(ctx context.Context, r *recordStore, m proto.Message) error {
				return r.InsertSession(ctx, tenant, m.(*blobstore_pb.UploadSession))
			},
			replace: func(ctx context.Context, r *recordStore, prev, next proto.Message) error {
				return r.ReplaceSession(ctx, tenant, prev.(*blobstore_pb.UploadSession), next.(*blobstore_pb.UploadSession))
			},
			read: func(ctx context.Context, r *recordStore) (proto.Message, error) {
				return nilable(r.FetchSession(ctx, tenant, tokenHash))
			},
			watch: func(ctx context.Context, r *recordStore) (iter.Seq2[RecordChange[proto.Message], error], error) {
				return asChanges(r.WatchSessions(ctx, tenant))
			},
		},
		{
			name: "BlobLink", row: link, changed: revoked,
			insert: func(ctx context.Context, r *recordStore, m proto.Message) error {
				return r.InsertLink(ctx, tenant, m.(*blobstore_pb.BlobLink))
			},
			replace: func(ctx context.Context, r *recordStore, prev, next proto.Message) error {
				return r.ReplaceLink(ctx, tenant, prev.(*blobstore_pb.BlobLink), next.(*blobstore_pb.BlobLink))
			},
			read: func(ctx context.Context, r *recordStore) (proto.Message, error) {
				return nilable(r.FetchLink(ctx, tenant, tokenHash))
			},
			watch: func(ctx context.Context, r *recordStore) (iter.Seq2[RecordChange[proto.Message], error], error) {
				return asChanges(r.WatchLinks(ctx, tenant))
			},
		},
		{
			name: "BlobLinkStats", row: stats, changed: more,
			insert: func(ctx context.Context, r *recordStore, m proto.Message) error {
				return r.InsertLinkStats(ctx, tenant, m.(*blobstore_pb.BlobLinkStats))
			},
			replace: func(ctx context.Context, r *recordStore, prev, next proto.Message) error {
				return r.ReplaceLinkStats(ctx, tenant, prev.(*blobstore_pb.BlobLinkStats), next.(*blobstore_pb.BlobLinkStats))
			},
			read: func(ctx context.Context, r *recordStore) (proto.Message, error) {
				return nilable(r.FetchLinkStats(ctx, tenant, tokenHash))
			},
			watch: func(ctx context.Context, r *recordStore) (iter.Seq2[RecordChange[proto.Message], error], error) {
				return asChanges(r.WatchLinkStats(ctx, tenant))
			},
		},
	}
}

// nilable keeps a typed nil row a nil proto.Message, so "absent" reads as nil.
func nilable[T any, P interface {
	*T
	proto.Message
}](row P, err error) (proto.Message, error) {
	if row == nil {
		return nil, err
	}
	return row, err
}

// nextChange reads the feed's next change, failing the test after a few seconds
// rather than hanging it.
func nextChange(t *testing.T, next func() (RecordChange[proto.Message], error, bool)) RecordChange[proto.Message] {
	t.Helper()
	type result struct {
		c   RecordChange[proto.Message]
		err error
		ok  bool
	}
	got := make(chan result, 1)
	go func() {
		c, err, ok := next()
		got <- result{c, err, ok}
	}()
	select {
	case r := <-got:
		if r.err != nil || !r.ok {
			t.Fatalf("watch ended: ok=%v err=%v", r.ok, r.err)
		}
		return r.c
	case <-time.After(5 * time.Second):
		t.Fatal("watch delivered nothing in 5s")
	}
	return RecordChange[proto.Message]{}
}

func TestRecordsWriteReadAndWatchEachRecordType(t *testing.T) {
	for _, tc := range recordCases() {
		t.Run(tc.name, func(t *testing.T) {
			records, fake := newStratumRecords(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Absent reads as (nil, nil): Get's NOT_FOUND is "no row", not a failure.
			if got, err := tc.read(ctx, records); err != nil || got != nil {
				t.Fatalf("read before the write: got %v, %v; want nil, nil", got, err)
			}

			// The watch is opened before the write, so the write must arrive as a
			// change after an empty snapshot.
			feed, err := tc.watch(ctx, records)
			if err != nil {
				t.Fatalf("opening the watch: %v", err)
			}
			next, stop := iter.Pull2(feed)
			defer stop()
			fake.waitWatching(t, testTenant, "blobstore."+tc.name)

			if err := tc.insert(ctx, records, tc.row); err != nil {
				t.Fatalf("write: %v", err)
			}
			if _, _, err := fake.get(testTenant, "blobstore."+tc.name, keyOf(tc.row)); err != nil {
				t.Fatalf("the write did not reach the store's write surface: %v", err)
			}
			got, err := tc.read(ctx, records)
			if err != nil || !proto.Equal(got, tc.row) {
				t.Fatalf("read after the write: got %v, %v; want %v", got, err, tc.row)
			}

			c := nextChange(t, next)
			if c.Snapshot || c.Deleted || c.Row == nil || !proto.Equal(*c.Row, tc.row) || c.Revision == 0 {
				t.Fatalf("watch delivered %+v; want the written row as a change with its revision", c)
			}

			// A replace against the row as read lands; one against a stale read is
			// refused as changed underneath, and nothing is overwritten.
			if err := tc.replace(ctx, records, tc.row, tc.changed); err != nil {
				t.Fatalf("replace against the stored row: %v", err)
			}
			if c := nextChange(t, next); c.Row == nil || !proto.Equal(*c.Row, tc.changed) {
				t.Fatalf("watch delivered %+v after the replace; want %v", c, tc.changed)
			}
			if err := tc.replace(ctx, records, tc.row, tc.row); !errors.Is(err, ErrRecordChanged) {
				t.Fatalf("replace against a stale read: got %v, want ErrRecordChanged", err)
			}
			if got, _ := tc.read(ctx, records); !proto.Equal(got, tc.changed) {
				t.Fatalf("a refused replace changed the row: got %v, want %v", got, tc.changed)
			}
		})
	}
}

func TestRecordsWatchSnapshotDeliversRowsWrittenBefore(t *testing.T) {
	for _, tc := range recordCases() {
		t.Run(tc.name, func(t *testing.T) {
			records, _ := newStratumRecords(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := tc.insert(ctx, records, tc.row); err != nil {
				t.Fatalf("write: %v", err)
			}
			feed, err := tc.watch(ctx, records)
			if err != nil {
				t.Fatalf("opening the watch: %v", err)
			}
			next, stop := iter.Pull2(feed)
			defer stop()
			c := nextChange(t, next)
			if !c.Snapshot || c.Row == nil || !proto.Equal(*c.Row, tc.row) {
				t.Fatalf("watch delivered %+v; want the stored row as a snapshot item", c)
			}
		})
	}
}

func TestRecordsWritesAreRefusedWhileRedoIsUnreachable(t *testing.T) {
	for _, tc := range recordCases() {
		t.Run(tc.name, func(t *testing.T) {
			records, fake := newStratumRecords(t)
			ctx := context.Background()
			if err := tc.insert(ctx, records, tc.row); err != nil {
				t.Fatalf("write before the outage: %v", err)
			}

			fake.mu.Lock()
			fake.redoDown = true
			fake.mu.Unlock()

			err := tc.replace(ctx, records, tc.row, tc.changed)
			if !errors.Is(err, ErrRecordStoreUnavailable) {
				t.Fatalf("replace while redo is unreachable: got %v, want ErrRecordStoreUnavailable", err)
			}
			if got, err := tc.read(ctx, records); err != nil || !proto.Equal(got, tc.row) {
				t.Fatalf("read while redo is unreachable: got %v, %v; want the stored row", got, err)
			}
		})
	}
}

func TestRecordsInsertOfAnExistingKeyIsRefused(t *testing.T) {
	records, _ := newStratumRecords(t)
	ctx := context.Background()
	for _, tc := range recordCases()[1:] { // Blob is Put, never inserted
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.insert(ctx, records, tc.row); err != nil {
				t.Fatalf("first insert: %v", err)
			}
			if err := tc.insert(ctx, records, tc.changed); !errors.Is(err, ErrRecordExists) {
				t.Fatalf("second insert of the key: got %v, want ErrRecordExists", err)
			}
		})
	}
}

func TestRecordsReplaceOfAnAbsentRowIsNotFound(t *testing.T) {
	records, _ := newStratumRecords(t)
	for _, tc := range recordCases() {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.replace(context.Background(), records, tc.row, tc.changed)
			if !errors.Is(err, ErrRecordNotFound) {
				t.Fatalf("replace of an absent row: got %v, want ErrRecordNotFound", err)
			}
		})
	}
}

// TestRecordStoreAnswersMapToTheirErrors pins the mapping the callers branch on,
// FAILED_PRECONDITION included: stratum answers it for a write owed REMOTE
// durability while the cross-region redo does not exist yet (redo#1 step 2).
// Nothing here declares REMOTE, but a write the store cannot make durable is a
// store that cannot take the write, not a bug in the caller.
func TestRecordStoreAnswersMapToTheirErrors(t *testing.T) {
	for _, tc := range []struct {
		code codes.Code
		want error
	}{
		{codes.AlreadyExists, ErrRecordExists},
		{codes.Aborted, ErrRecordChanged},
		{codes.NotFound, ErrRecordNotFound},
		{codes.Unavailable, ErrRecordStoreUnavailable},
		{codes.FailedPrecondition, ErrRecordStoreUnavailable},
		// The store's route check: a call routed to another tenant, or a row
		// outside the tenant it is routed to (tacplus-dev/tacplus#207).
		{codes.PermissionDenied, ErrRecordOutsideTenant},
	} {
		err := storeError("writing", status.Error(tc.code, "x"))
		if !errors.Is(err, tc.want) {
			t.Errorf("%v: got %v, want %v", tc.code, err, tc.want)
		}
		if status.Code(err) != tc.code {
			t.Errorf("%v: the gRPC status is lost: %v", tc.code, err)
		}
	}
}

func keyOf(m proto.Message) string {
	switch r := m.(type) {
	case *blobstore_pb.Blob:
		return r.GetBlobId()
	case *blobstore_pb.UploadSession:
		return r.GetUploadId()
	case *blobstore_pb.BlobLink:
		return r.GetTokenHash()
	case *blobstore_pb.BlobLinkStats:
		return r.GetTokenHash()
	}
	return ""
}
