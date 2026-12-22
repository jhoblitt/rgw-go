//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // Content-MD5 is an MD5
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// lcGateUser owns the lifecycle gate's buckets and holds the metadata cap
// its bucket instance puts need. Its name and keys are fixed, so a run that
// stopped partway leaves it for the next run to remove first.
const lcGateUser = "lifecycle-gate"

var lcGateKey = keyPair{access: "LCGATEEXAMPLEKEY0001", secret: "lcGateExampleSecret" + strings.Repeat("0", 20) + "1"}

// lcMaxShardEntries bounds one read of a lifecycle shard's omap; a shard
// holding more fails the spec rather than hiding an entry.
const lcMaxShardEntries = 1000

// abortsOnInstancePut is the Ceph versions whose radosgw aborts on a metadata
// put over an existing bucket instance (docs/ceph-upstream-bugs.md,
// "Tentacle's radosgw aborts on a metadata put over an existing bucket
// instance"). A version is listed once its tag is known to lack the fix, so
// a later release runs the case.
var abortsOnInstancePut = []string{"20.2.0", "20.2.1", "20.2.2", "20.2.3", "20.2.4", "20.2.5", "20.2.6"}

// lcGateRules is a configuration holding each element of the lifecycle
// grammar: a Filter of an And of a prefix, tags and both sizes, of one tag,
// of one size and of a prefix alone; Expiration by days, by date and of
// expired delete markers; Transition and NoncurrentVersionTransition; a
// NoncurrentVersionExpiration that keeps newer versions; and an upload's
// abort. Its IDs are in order, and its transitions by class, as both gateways
// store and serve them.
func lcGateRules() []s3types.LifecycleRule {
	return []s3types.LifecycleRule{
		{
			ID: aws.String("a-and"), Status: s3types.ExpirationStatusEnabled,
			Filter: &s3types.LifecycleRuleFilter{And: &s3types.LifecycleRuleAndOperator{
				Prefix:                aws.String("logs/"),
				Tags:                  []s3types.Tag{{Key: aws.String("class"), Value: aws.String("cold")}, {Key: aws.String("team"), Value: aws.String("a&b")}},
				ObjectSizeGreaterThan: aws.Int64(1024), ObjectSizeLessThan: aws.Int64(1 << 30),
			}},
			Transitions: []s3types.Transition{{Days: aws.Int32(20), StorageClass: "FROZEN"}, {Days: aws.Int32(10), StorageClass: "LUKEWARM"}},
			Expiration:  &s3types.LifecycleExpiration{Days: aws.Int32(30)},
		},
		{
			ID: aws.String("b-noncurrent"), Status: s3types.ExpirationStatusEnabled,
			Filter:                       &s3types.LifecycleRuleFilter{Prefix: aws.String("versions/")},
			NoncurrentVersionTransitions: []s3types.NoncurrentVersionTransition{{NoncurrentDays: aws.Int32(2), StorageClass: "LUKEWARM"}},
			NoncurrentVersionExpiration:  &s3types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(5), NewerNoncurrentVersions: aws.Int32(3)},
		},
		{
			ID: aws.String("c-uploads"), Status: s3types.ExpirationStatusEnabled,
			Filter:                         &s3types.LifecycleRuleFilter{Prefix: aws.String("uploads/")},
			Expiration:                     &s3types.LifecycleExpiration{ExpiredObjectDeleteMarker: aws.Bool(true)},
			AbortIncompleteMultipartUpload: &s3types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(7)},
		},
		{
			ID: aws.String("d-date"), Status: s3types.ExpirationStatusDisabled,
			Filter:     &s3types.LifecycleRuleFilter{Tag: &s3types.Tag{Key: aws.String("class"), Value: aws.String("old")}},
			Expiration: &s3types.LifecycleExpiration{Date: aws.Time(time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC))},
		},
		{
			ID: aws.String("e-size"), Status: s3types.ExpirationStatusEnabled,
			Filter:     &s3types.LifecycleRuleFilter{ObjectSizeGreaterThan: aws.Int64(4096)},
			Expiration: &s3types.LifecycleExpiration{Days: aws.Int32(365)},
		},
	}
}

// putLifecycle is PutBucketLifecycleConfiguration of rules on bucket through g.
func putLifecycle(ctx context.Context, g vGateway, bucket string, rules []s3types.LifecycleRule) error {
	_, err := g.s3.PutBucketLifecycleConfiguration(ctx, &awss3.PutBucketLifecycleConfigurationInput{
		Bucket: aws.String(bucket), LifecycleConfiguration: &s3types.BucketLifecycleConfiguration{Rules: rules},
	})
	return err
}

// deleteLifecycle is DeleteBucketLifecycle of bucket through g.
func deleteLifecycle(ctx context.Context, g vGateway, bucket string) error {
	_, err := g.s3.DeleteBucketLifecycle(ctx, &awss3.DeleteBucketLifecycleInput{Bucket: aws.String(bucket)})
	return err
}

// lcAnswer is a GET of a bucket's lifecycle configuration: the status, and
// the document of a 200 or the code of an error.
type lcAnswer struct {
	status int
	body   string
}

// lcNone is the answer for a bucket without a configuration.
var lcNone = lcAnswer{status: http.StatusNotFound, body: "NoSuchLifecycleConfiguration"}

// lcServed is g's GetBucketLifecycleConfiguration of bucket. It fails gm and
// not the spec, so that an Eventually can poll it.
func lcServed(ctx context.Context, gm Gomega, g vGateway, bucket string) lcAnswer {
	status, body, err := vRequest(ctx, g, http.MethodGet, "/"+bucket+"?lifecycle")
	gm.Expect(err).NotTo(HaveOccurred(), "GetBucketLifecycleConfiguration of %s through %s", bucket, g.name)
	if status != http.StatusOK {
		return lcAnswer{status: status, body: xmlElement(body, "Code")}
	}
	return lcAnswer{status: status, body: string(body)}
}

// expectLCServed waits for g to answer want for bucket's configuration:
// another gateway's write reaches g's cache through its notify.
func expectLCServed(ctx context.Context, g vGateway, bucket string, want lcAnswer) {
	GinkgoHelper()
	Eventually(func(gm Gomega) lcAnswer { return lcServed(ctx, gm, g, bucket) }).
		WithContext(ctx).WithTimeout(10*time.Second).WithPolling(100*time.Millisecond).
		Should(Equal(want), "GetBucketLifecycleConfiguration of %s through %s", bucket, g.name)
}

// lcEntry is a bucket's lifecycle entry as RADOS holds it: the shard object
// whose omap names it, and the value there.
type lcEntry struct {
	shard string
	value []byte
}

// allLCEntries is every entry in the zone's lifecycle shards by its key,
// read from the shards themselves, so that one on a shard no gateway would
// look in is found too.
func allLCEntries(ctx context.Context) map[string][]lcEntry {
	GinkgoHelper()
	lcPool := store.ZoneParams().LCPool
	h := pool(ctx, lcPool)
	found := map[string][]lcEntry{}
	for _, oid := range listOIDs(ctx, lcPool) {
		if !strings.HasPrefix(oid, "lc.") {
			continue
		}
		rop := radosclient.NewReadOp()
		omap := rop.OmapGetVals("", "", lcMaxShardEntries)
		_, err := h.Read(ctx, oid, rop, radosclient.OpFlagNone)
		Expect(err).NotTo(HaveOccurred(), "reading the omap of %s", oid)
		Expect(omap.Err).NotTo(HaveOccurred(), "reading the omap of %s", oid)
		Expect(omap.More).To(BeFalse(), "%s holds more than %d entries", oid, lcMaxShardEntries)
		for k, v := range omap.Values {
			found[k] = append(found[k], lcEntry{shard: oid, value: v})
		}
	}
	return found
}

// lcEntries is every entry of bucket b in the zone's lifecycle shards. A
// bucket has one or none.
func lcEntries(ctx context.Context, b meta.BucketID) []lcEntry {
	GinkgoHelper()
	return allLCEntries(ctx)[b.Tenant+":"+b.Name+":"+b.Marker]
}

// lcListed is an entry of radosgw-admin lc list. Squid's names the entry's
// shard and Tentacle's does not
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_admin.cc#L8853-L8868 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/radosgw-admin/radosgw-admin.cc#L9372-L9385 at v20.2.4).
type lcListed struct {
	Bucket  string `json:"bucket"`
	Shard   string `json:"shard"`
	Started string `json:"started"`
	Status  string `json:"status"`
}

// lcListedOf is radosgw-admin lc list's entries for bucket b.
func lcListedOf(ctx context.Context, b meta.BucketID) []lcListed {
	GinkgoHelper()
	var all []lcListed
	adminJSON(ctx, &all, "lc", "list")
	of := []lcListed{}
	for _, e := range all {
		if e.Bucket == b.Tenant+":"+b.Name+":"+b.Marker {
			of = append(of, e)
		}
	}
	return of
}

// expectLCEntry requires bucket b to have one lifecycle entry, which no
// worker has claimed, and radosgw-admin to list it where it is, and
// returns it.
func expectLCEntry(ctx context.Context, b meta.BucketID, what string) lcEntry {
	GinkgoHelper()
	es := lcEntries(ctx, b)
	Expect(es).To(HaveLen(1), "%s's lifecycle entries %s", b.Name, what)
	want := lcListed{Bucket: b.Tenant + ":" + b.Name + ":" + b.Marker, Started: "Thu, 01 Jan 1970 00:00:00 GMT", Status: "UNINITIAL"}
	if manifest.Release == "squid" {
		want.Shard = es[0].shard
	}
	Expect(lcListedOf(ctx, b)).To(Equal([]lcListed{want}), "radosgw-admin lc list's entries of %s %s", b.Name, what)
	return es[0]
}

// expectNoLCEntry requires bucket b to have no lifecycle entry on any shard.
func expectNoLCEntry(ctx context.Context, b meta.BucketID, what string) {
	GinkgoHelper()
	Expect(lcEntries(ctx, b)).To(BeEmpty(), "%s's lifecycle entries %s", b.Name, what)
	Expect(lcListedOf(ctx, b)).To(BeEmpty(), "radosgw-admin lc list's entries of %s %s", b.Name, what)
}

// lcGateBucket creates a bucket of lcGateUser's through g and returns its
// name and id. lcGateUser's removal removes it.
func lcGateBucket(ctx context.Context, g vGateway) (string, meta.BucketID) {
	GinkgoHelper()
	name := randName("lc")
	_, err := g.s3.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(name)})
	Expect(err).NotTo(HaveOccurred(), "creating %s through %s", name, g.name)
	rec, err := store.GetBucket(ctx, "", name)
	Expect(err).NotTo(HaveOccurred(), "GetBucket %s", name)
	return name, rec.Info.Bucket
}

// lcPutRaw sends body as bucket's lifecycle configuration to g with
// Content-MD5 sum, whatever its length, and returns the status and the
// error's code, "" for a success.
func lcPutRaw(ctx context.Context, g vGateway, bucket string, body, sum []byte) lcAnswer {
	GinkgoHelper()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, g.url+"/"+bucket+"?lifecycle", bytes.NewReader(body))
	Expect(err).NotTo(HaveOccurred())
	req.Header.Set("Content-MD5", base64.StdEncoding.EncodeToString(sum))
	req.Header.Set("X-Amz-Content-Sha256", unsignedPayloadHash)
	Expect(v4.NewSigner().SignHTTP(ctx, g.key.creds(), req, unsignedPayloadHash, "s3", "us-east-1", time.Now())).To(Succeed())
	resp, err := rawClient.Do(req)
	Expect(err).NotTo(HaveOccurred(), "PutBucketLifecycleConfiguration of %s through %s", bucket, g.name)
	defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
	b, err := io.ReadAll(resp.Body)
	Expect(err).NotTo(HaveOccurred(), "reading PutBucketLifecycleConfiguration of %s through %s", bucket, g.name)
	return lcAnswer{status: resp.StatusCode, body: xmlElement(b, "Code")}
}

// The lifecycle gate holds rgw-go and the Rook store's radosgw, on one zone,
// to one another's lifecycle configurations: the document, the attr and the
// shard entry either writes, and every bucket operation that writes or drops
// the entry beside them. Neither gateway's lifecycle worker runs, so an
// entry changes only as the specs change it. Where radosgw's own defects
// meet the cases, both answers are asserted, radosgw's per release, so that
// a pin whose radosgw answers otherwise fails here and its entry in
// docs/ceph-upstream-bugs.md is brought up to date. A lost race's answers are
// recorded instead, as no run has to lose one.
var _ = Describe("the lifecycle gate", Ordered, ContinueOnFailure, Label("integration", "rgw-go", "phase2", "lifecycle"), func() {
	var gateways map[string]vGateway

	BeforeAll(func(ctx SpecContext) {
		removeUserFixtures(ctx, lcGateUser)
		DeferCleanup(removeUserFixtures, lcGateUser)
		createUser(ctx, lcGateUser, lcGateKey, "--caps", "metadata=*")
		gateways = newVGateways(lcGateKey)
	})

	DescribeTable("serves, stores and removes one lifecycle configuration alike through either gateway",
		func(ctx SpecContext, writer string) {
			w, r := gateways[writer], gateways[wpOtherGateway(writer)]
			bucket, id := lcGateBucket(ctx, w)
			// Each gateway caches the bucket here, so the other's write
			// reaches it only through that gateway's notify.
			expectLCServed(ctx, w, bucket, lcNone)
			expectLCServed(ctx, r, bucket, lcNone)

			// put writes the configuration through g and returns the document
			// both gateways then serve, the attr and the entry.
			put := func(g vGateway) (string, []byte, lcEntry) {
				GinkgoHelper()
				By("putting the configuration through " + g.name)
				Expect(putLifecycle(ctx, g, bucket, lcGateRules())).To(Succeed(), "PutBucketLifecycleConfiguration through %s", g.name)
				served := lcServed(ctx, Default, g, bucket)
				Expect(served.status).To(Equal(http.StatusOK), "GetBucketLifecycleConfiguration through %s, which wrote it: %s", g.name, served.body)
				expectLCServed(ctx, gateways[wpOtherGateway(g.name)], bucket, served)
				for _, by := range gateways {
					out, err := by.s3.GetBucketLifecycleConfiguration(ctx, &awss3.GetBucketLifecycleConfigurationInput{Bucket: aws.String(bucket)})
					Expect(err).NotTo(HaveOccurred(), "GetBucketLifecycleConfiguration through %s", by.name)
					Expect(out.Rules).To(Equal(lcGateRules()), "the rules %s serves, of the configuration %s wrote", by.name, g.name)
				}
				attrs := bucketAttrs(ctx, bucket)
				Expect(attrs).To(HaveKey(op.AttrLC), "the attrs after the put through %s", g.name)
				return served.body, attrs[op.AttrLC], expectLCEntry(ctx, id, "after the put through "+g.name)
			}
			remove := func(g vGateway) {
				GinkgoHelper()
				By("deleting it through " + g.name)
				Expect(deleteLifecycle(ctx, g, bucket)).To(Succeed(), "DeleteBucketLifecycle through %s", g.name)
				Expect(bucketAttrs(ctx, bucket)).NotTo(HaveKey(op.AttrLC), "the attrs after the delete through %s", g.name)
				expectNoLCEntry(ctx, id, "after the delete through "+g.name)
				expectLCServed(ctx, w, bucket, lcNone)
				expectLCServed(ctx, r, bucket, lcNone)
			}

			doc, attr, entry := put(w)
			remove(r)
			docAgain, attrAgain, entryAgain := put(r)
			Expect(docAgain).To(Equal(doc), "the document served of %s's put against %s's", r.name, w.name)
			Expect(attrAgain).To(Equal(attr), "the %s %s stored against %s's", op.AttrLC, r.name, w.name)
			Expect(entryAgain).To(Equal(entry), "the shard and value of the entry %s set against %s's", r.name, w.name)
			remove(w)
		},
		Entry("written by radosgw, removed by rgw-go", "radosgw", SpecTimeout(3*time.Minute)),
		Entry("written by rgw-go, removed by radosgw", "rgw-go", SpecTimeout(3*time.Minute)),
	)

	DescribeTable("leaves no entry for a bucket deleted with its lifecycle configuration",
		func(ctx SpecContext, writer string) {
			w, d := gateways[writer], gateways[wpOtherGateway(writer)]
			bucket, id := lcGateBucket(ctx, w)
			Expect(putLifecycle(ctx, w, bucket, lcGateRules())).To(Succeed(), "PutBucketLifecycleConfiguration through %s", writer)
			expectLCEntry(ctx, id, "after the put through "+writer)

			_, err := d.s3.DeleteBucket(ctx, &awss3.DeleteBucketInput{Bucket: aws.String(bucket)})
			Expect(err).NotTo(HaveOccurred(), "DeleteBucket of %s through %s", bucket, d.name)
			expectNoLCEntry(ctx, id, "after DeleteBucket through "+d.name)
		},
		Entry("configured through radosgw, deleted through rgw-go", "radosgw", SpecTimeout(2*time.Minute)),
		Entry("configured through rgw-go, deleted through radosgw", "rgw-go", SpecTimeout(2*time.Minute)),
	)

	// The metadata put's side effect on the lifecycle index, put_post's
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L2900-L2928 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L3010-L3040 at v20.2.4).
	DescribeTable("sets and drops the entry as an instance is put with and without its configuration through the admin API",
		func(ctx SpecContext, putter string) {
			if putter == "radosgw" && slices.Contains(abortsOnInstancePut, manifest.CephVersion) {
				Skip("radosgw " + manifest.CephVersion + " aborts on a metadata put over an existing bucket instance: " +
					"it lacks https://github.com/ceph/ceph/pull/72994 and https://github.com/ceph/ceph/pull/73349")
			}
			p, o := gateways[putter], gateways[wpOtherGateway(putter)]
			bucket, id := lcGateBucket(ctx, o)
			path := "/admin/metadata/bucket.instance?key=" + url.QueryEscape(id.Name+":"+id.ID)
			document := func() []byte {
				GinkgoHelper()
				resp := adminCall(ctx, adminOf(o), lcGateKey, http.MethodGet, path)
				Expect(resp.status).To(Equal(http.StatusOK), "the instance of %s through %s: %s", bucket, o.name, resp.body)
				return resp.body
			}
			putInstance := func(doc []byte, what string) {
				GinkgoHelper()
				resp := adminSend(ctx, adminOf(p), lcGateKey, http.MethodPut, path, doc)
				Expect(resp.status).To(BeElementOf(http.StatusOK, http.StatusNoContent), "putting the instance of %s %s through %s: %s", bucket, what, putter, resp.body)
			}

			without := document()
			Expect(putLifecycle(ctx, o, bucket, lcGateRules())).To(Succeed(), "PutBucketLifecycleConfiguration through %s", o.name)
			served := lcServed(ctx, Default, o, bucket)
			Expect(served.status).To(Equal(http.StatusOK), "GetBucketLifecycleConfiguration through %s: %s", o.name, served.body)
			entry := expectLCEntry(ctx, id, "after the put through "+o.name)
			with := document()
			Expect(lcInstanceAttrs(without)).NotTo(ContainElement(op.AttrLC), "the instance's attrs before the configuration")
			Expect(lcInstanceAttrs(with)).To(ContainElement(op.AttrLC), "the instance's attrs with the configuration")
			Expect(deleteLifecycle(ctx, o, bucket)).To(Succeed(), "DeleteBucketLifecycle through %s", o.name)
			expectNoLCEntry(ctx, id, "after the delete through "+o.name)

			putInstance(with, "with its configuration")
			Expect(expectLCEntry(ctx, id, "after the instance put with it through "+putter)).To(Equal(entry), "the entry %s's instance put set against %s's", putter, o.name)
			expectLCServed(ctx, p, bucket, served)
			expectLCServed(ctx, o, bucket, served)

			putInstance(without, "without it")
			expectNoLCEntry(ctx, id, "after the instance put without it through "+putter)
			expectLCServed(ctx, p, bucket, lcNone)
			expectLCServed(ctx, o, bucket, lcNone)
		},
		Entry("through rgw-go", "rgw-go", SpecTimeout(3*time.Minute)),
		Entry("through radosgw", "radosgw", SpecTimeout(3*time.Minute)),
	)

	// rgw-go refuses a configuration on an indexless bucket on both releases
	// (docs/differences.md, "PutBucketLifecycleConfiguration refuses an
	// indexless bucket on Squid too"); Squid's radosgw stores it, the
	// reproduction of docs/ceph-upstream-bugs.md, "Squid stores a lifecycle
	// configuration on an indexless bucket, which its worker cannot list".
	// The bucket is made indexless in its stored layout alone, as a
	// placement target of that index type would change the zone for every
	// other suite.
	It("refuses a configuration on an indexless bucket through rgw-go, which Squid's radosgw stores", func(ctx SpecContext) {
		bucket, id := lcGateBucket(ctx, gateways["radosgw"])
		setType := func(ctx context.Context, t meta.IndexType) {
			GinkgoHelper()
			rec, err := store.GetBucketInstance(ctx, id)
			Expect(err).NotTo(HaveOccurred(), "GetBucketInstance %s", bucket)
			rec.Info.Layout.Current.Layout.Type = t
			Expect(store.PutBucketInfo(ctx, rec)).To(Succeed(), "giving %s the index type %s", bucket, t)
		}
		setType(ctx, meta.IndexIndexless)
		DeferCleanup(func(ctx context.Context) { setType(ctx, meta.IndexNormal) }, NodeTimeout(time.Minute))

		Eventually(func() lockAnswer { return answerOf(putLifecycle(ctx, gateways["rgw-go"], bucket, lcGateRules())) }).
			WithContext(ctx).WithTimeout(10*time.Second).WithPolling(100*time.Millisecond).Should(Equal(lockAnswer{
			status: http.StatusMethodNotAllowed, code: "MethodNotAllowed", message: "Indexless buckets do not support lifecycle policy",
		}), "rgw-go's PutBucketLifecycleConfiguration of the indexless %s", bucket)
		Expect(bucketAttrs(ctx, bucket)).NotTo(HaveKey(op.AttrLC), "the attrs after rgw-go's refusal")
		expectNoLCEntry(ctx, id, "after rgw-go's refusal")

		a := answerOf(putLifecycle(ctx, gateways["radosgw"], bucket, lcGateRules()))
		// radosgw writes the instance from the copy it read, so an instance
		// still indexless is one radosgw knew to be so.
		Expect(instanceOf(ctx, bucket).Layout.Current.Layout.Type).To(Equal(meta.IndexIndexless), "the index type radosgw's put left")
		_, stored := bucketAttrs(ctx, bucket)[op.AttrLC]
		entries := len(lcEntries(ctx, id))
		want := lockAnswer{status: http.StatusMethodNotAllowed, code: "MethodNotAllowed", message: "Indexless buckets do not support lifecycle policy"}
		if manifest.Release == "squid" {
			want = lockAnswer{}
		}
		const entry = "%s's radosgw and an indexless bucket; an answer that changed changes the entry " +
			"\"Squid stores a lifecycle configuration on an indexless bucket, which its worker cannot list\" in docs/ceph-upstream-bugs.md"
		Expect(a).To(Equal(want), "the answer to PutBucketLifecycleConfiguration: "+entry, manifest.CephVersion)
		Expect(stored).To(Equal(manifest.Release == "squid"), "whether the attr is stored: "+entry, manifest.CephVersion)
		Expect(entries).To(Equal(map[string]int{"squid": 1, "tentacle": 0}[manifest.Release]), "the lifecycle entries: "+entry, manifest.CephVersion)
	}, SpecTimeout(2*time.Minute))

	// Lifecycle configuration writes race a tagging writer on one bucket.
	// rgw-go's retry a lost race (docs/differences.md, "A lifecycle
	// configuration put or delete that loses a race is retried, and
	// authorized again"); radosgw's answers are recorded, the reproduction of
	// docs/ceph-upstream-bugs.md, "radosgw's lifecycle configuration put and
	// delete fail on a lost bucket race instead of retrying".
	It("stores and removes a configuration through rgw-go while tags are put on the bucket, and records radosgw's answers to the same", func(ctx SpecContext) {
		const rounds, alone = 40, 10
		// Without the tagging writer the same puts and deletes all succeed
		// through either gateway, so a conflict beside it is a lost race.
		for _, g := range gateways {
			bucket, _ := lcGateBucket(ctx, g)
			for i := range alone {
				Expect(answerOf(putLifecycle(ctx, g, bucket, lcGateRules()))).To(BeZero(), "%s's put %d with no other writer", g.name, i)
				Expect(answerOf(deleteLifecycle(ctx, g, bucket))).To(BeZero(), "%s's delete %d with no other writer", g.name, i)
			}
		}

		// race puts and deletes the configuration through g, rounds times or
		// until done, and returns how many tag sets landed beside them.
		race := func(g vGateway, done func(put, del lockAnswer) bool) int {
			GinkgoHelper()
			bucket, _ := lcGateBucket(ctx, g)
			tagCtx, stop := context.WithCancel(ctx)
			tagged := make(chan int, 1)
			go func() {
				n := 0
				for i := 0; tagCtx.Err() == nil; i++ {
					_, err := g.s3.PutBucketTagging(tagCtx, &awss3.PutBucketTaggingInput{
						Bucket:  aws.String(bucket),
						Tagging: &s3types.Tagging{TagSet: []s3types.Tag{{Key: aws.String("round"), Value: aws.String(strconv.Itoa(i))}}},
					})
					if err == nil {
						n++
					}
				}
				tagged <- n
			}()
			defer stop()
			for range rounds {
				put := answerOf(putLifecycle(ctx, g, bucket, lcGateRules()))
				if done(put, answerOf(deleteLifecycle(ctx, g, bucket))) {
					break
				}
			}
			stop()
			return <-tagged
		}

		tags := race(gateways["rgw-go"], func(put, del lockAnswer) bool {
			Expect(put).To(BeZero(), "rgw-go's PutBucketLifecycleConfiguration beside a tagging writer")
			Expect(del).To(BeZero(), "rgw-go's DeleteBucketLifecycle beside a tagging writer")
			return false
		})
		Expect(tags).To(BeNumerically(">=", rounds), "the tag sets put beside rgw-go's %d puts and deletes, which must have raced them", rounds)

		var puts, dels, tried int
		others := []lockAnswer{}
		lost := func(a lockAnswer) int {
			switch {
			case a.status == http.StatusConflict && a.code == "ConcurrentModification":
				return 1
			case a != (lockAnswer{}):
				others = append(others, a)
			}
			return 0
		}
		race(gateways["radosgw"], func(put, del lockAnswer) bool {
			tried++
			puts += lost(put)
			dels += lost(del)
			return puts > 0 && dels > 0
		})
		AddReportEntry("radosgw's lifecycle configuration put and delete fail on a lost bucket race instead of retrying: radosgw's answers beside a tagging writer",
			fmt.Sprintf("%d rounds; 409 ConcurrentModification to %d puts and %d deletes; other errors %+v; reproduced: put %t, delete %t",
				tried, puts, dels, others, puts > 0, dels > 0))
	}, SpecTimeout(3*time.Minute))

	// A Content-MD5 of 15 bytes, the body's MD5 but for its last byte, is not
	// a digest: rgw-go refuses it (docs/differences.md,
	// "PutBucketLifecycleConfiguration answers a Content-MD5 that is not a
	// 16-byte digest with InvalidDigest, before reading the body"). radosgw
	// compares 16 bytes, its string's NUL the last, so it takes the value
	// when the MD5 ends in 0, the reproduction of
	// docs/ceph-upstream-bugs.md, "radosgw's PutBucketLifecycle compares 16
	// bytes of a Content-MD5 of any length".
	It("refuses a Content-MD5 one byte short through rgw-go, which radosgw takes", func(ctx SpecContext) {
		var body []byte
		var sum [md5.Size]byte
		for i := 0; body == nil || sum[md5.Size-1] != 0; i++ {
			body = fmt.Appendf(nil, `<LifecycleConfiguration><Rule><ID>rule-%d</ID><Filter><Prefix>p/</Prefix></Filter>`+
				`<Status>Enabled</Status><Expiration><Days>365</Days></Expiration></Rule></LifecycleConfiguration>`, i)
			sum = md5.Sum(body) //nolint:gosec // Content-MD5 is an MD5
		}
		for _, g := range gateways {
			bucket, _ := lcGateBucket(ctx, g)
			Expect(lcPutRaw(ctx, g, bucket, body, sum[:])).To(Equal(lcAnswer{status: http.StatusOK}), "the body with its whole MD5 through %s", g.name)
			a := lcPutRaw(ctx, g, bucket, body, sum[:md5.Size-1])
			if g.name == "rgw-go" {
				Expect(a).To(Equal(lcAnswer{status: http.StatusBadRequest, body: "InvalidDigest"}), "rgw-go's answer to 15 bytes of the body's MD5")
				continue
			}
			Expect(a).To(Equal(lcAnswer{status: http.StatusOK}), "radosgw %s's answer to 15 bytes of an MD5 ending in 0; one that changed changes the entry "+
				"\"radosgw's PutBucketLifecycle compares 16 bytes of a Content-MD5 of any length\" in docs/ceph-upstream-bugs.md", manifest.CephVersion)
		}
	}, SpecTimeout(time.Minute))

	// A current version under a noncurrent rule alone does not expire, so
	// rgw-go sends no x-amz-expiration (docs/differences.md,
	// "x-amz-expiration names the Expiration rule alone on Tentacle");
	// Tentacle's radosgw names the noncurrent rule, the reproduction of
	// docs/ceph-upstream-bugs.md, "radosgw's x-amz-expiration reports a
	// NoncurrentVersionExpiration rule".
	It("sends no x-amz-expiration through rgw-go for a current version under a noncurrent rule, where Tentacle's radosgw sends one", func(ctx SpecContext) {
		radosgw, rgwgo := gateways["radosgw"], gateways["rgw-go"]
		bucket, _ := lcGateBucket(ctx, radosgw)
		setVersioning(ctx, radosgw, bucket, s3types.BucketVersioningStatusEnabled)
		Expect(putLifecycle(ctx, radosgw, bucket, []s3types.LifecycleRule{{
			ID: aws.String("noncurrent"), Status: s3types.ExpirationStatusEnabled, Filter: &s3types.LifecycleRuleFilter{Prefix: aws.String("")},
			NoncurrentVersionExpiration: &s3types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(5)},
		}})).To(Succeed(), "PutBucketLifecycleConfiguration through radosgw")
		expectLCServed(ctx, rgwgo, bucket, lcServed(ctx, Default, radosgw, bucket))
		putVersion(ctx, radosgw, bucket, "obj", []byte("current"))

		status, h, _ := lockSend(ctx, rgwgo, http.MethodHead, versionPath(bucket, "obj", ""))
		Expect(status).To(Equal(http.StatusOK), "HEAD through rgw-go")
		Expect(h.Values("x-amz-expiration")).To(BeEmpty(), "rgw-go's x-amz-expiration of a current version")
		status, h, _ = lockSend(ctx, radosgw, http.MethodHead, versionPath(bucket, "obj", ""))
		Expect(status).To(Equal(http.StatusOK), "HEAD through radosgw")
		want := BeEmpty()
		if manifest.Release == "tentacle" {
			want = ConsistOf(ContainSubstring(`rule-id="noncurrent"`))
		}
		Expect(h.Values("x-amz-expiration")).To(want, "radosgw %s's x-amz-expiration of a current version; one that changed changes the entry "+
			"\"radosgw's x-amz-expiration reports a NoncurrentVersionExpiration rule\" in docs/ceph-upstream-bugs.md", manifest.CephVersion)
	}, SpecTimeout(time.Minute))
})

// lcInstanceAttrs is the names of the attrs in the bucket.instance metadata
// document doc.
func lcInstanceAttrs(doc []byte) []string {
	GinkgoHelper()
	var d struct {
		Data struct {
			Attrs []struct {
				Key string `json:"key"`
			} `json:"attrs"`
		} `json:"data"`
	}
	Expect(json.Unmarshal(doc, &d)).To(Succeed(), "decoding %s", doc)
	names := make([]string, 0, len(d.Data.Attrs))
	for _, a := range d.Data.Attrs {
		names = append(names, a.Key)
	}
	return names
}
