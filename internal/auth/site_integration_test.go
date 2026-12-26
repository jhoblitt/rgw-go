//go:build integration

package auth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"log/slog"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// newUncachedStore is a store at fixedNow without the metadata cache, so that
// every lookup reads the cluster, where a spec can record it, refuse it or
// change what it finds.
func newUncachedStore(ctx context.Context) *cephsite.Store {
	GinkgoHelper()
	return cephsite.New(ctx, cephsite.Config{Now: fixedNow, Options: map[string]string{"rgw_cache_enabled": "false"}})
}

// lookups records what is asked, from now on, of the pools that hold the
// users, the indexes of their access keys, Swift keys and emails, and the
// accounts.
func lookups(store *cephsite.Store) *cephtap.Log {
	GinkgoHelper()
	p := store.ZoneParams()
	pools := []cephtap.Match{
		cephtap.In(p.UserUIDPool), cephtap.In(p.UserKeysPool), cephtap.In(p.UserSwiftPool),
		cephtap.In(p.UserEmailPool), cephtap.In(p.AccountPool),
	}
	return store.Site.Record(func(o cephtap.Op) bool {
		return slices.ContainsFunc(pools, func(in cephtap.Match) bool { return in(o) })
	})
}

// objects names the objects of the log's operations, in order.
func objects(log *cephtap.Log) []string {
	ops := log.Ops()
	names := make([]string, len(ops))
	for i := range ops {
		names[i] = ops[i].OID
	}
	return names
}

// indexKey has the access key's index object name the user id, as no gateway
// leaves it for a key that is inactive.
func indexKey(store *cephsite.Store, key, id string) {
	GinkgoHelper()
	e := denc.NewEncoder()
	meta.UID(id).Encode(e, store.Site.Release())
	pool, ns, oid := store.AccessKey(key)
	store.Site.Put(pool, ns, oid, e.Bytes())
}

// editUser changes the stored record of the user id alone: the index objects
// of its keys stay as they are.
func editUser(store *cephsite.Store, id string, change func(*meta.UserInfo)) {
	GinkgoHelper()
	pool, ns, oid := store.User(meta.ParseUserID(id))
	store.Site.Edit(pool, ns, oid, func(o *cephstate.Object) {
		GinkgoHelper()
		d := denc.NewDecoder(o.Data)
		u := meta.DecodeUserObject(d)
		Expect(d.Err()).NotTo(HaveOccurred())
		change(&u.Info)
		e := denc.NewEncoder()
		u.Encode(e, store.Site.Release())
		o.Data = e.Bytes()
	})
}

// captureLog sends slog's default logger to a buffer as JSON until the spec
// ends, through the request-id handler the binary installs. slog.SetDefault
// also points the log package at the new handler, and restoring the old
// default leaves it there, so log's writer and flags are restored too.
func captureLog() *bytes.Buffer {
	var buf bytes.Buffer
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(op.NewLogHandler(slog.NewJSONHandler(&buf, nil))))
	DeferCleanup(func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	return &buf
}

// logRecords decodes the JSON lines captureLog collected.
func logRecords(buf *bytes.Buffer) []map[string]any {
	var recs []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var rec map[string]any
		Expect(json.Unmarshal([]byte(line), &rec)).To(Succeed())
		recs = append(recs, rec)
	}
	return recs
}

// failedKeyLookup matches the log record of a key lookup that failed with
// code, and that holds nothing else but the request's id. The driver's errors
// leave the key out, so a record that quoted one would not show the key.
func failedKeyLookup(code string) types.GomegaMatcher {
	return SatisfyAll(
		HaveKeyWithValue("level", "ERROR"),
		HaveKeyWithValue("msg", "access key lookup failed"),
		HaveKeyWithValue("code", code),
		WithTransform(func(rec map[string]any) (others []string) {
			for k := range rec {
				switch k {
				case "time", "level", "msg", "code", "request_id":
				default:
					others = append(others, k)
				}
			}
			return others
		}, BeEmpty()),
	)
}
