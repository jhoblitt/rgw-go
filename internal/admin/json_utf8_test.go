//go:build integration

package admin_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/admin"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// jsonMark and xmlMark are one mark of an admin document's text: U+FFFD and a
// byte as two upper-case hex digits, which JSON writes for a byte past ASCII
// alone.
var (
	jsonMark = regexp.MustCompile("\ufffd[89A-F][0-9A-F]")
	xmlMark  = regexp.MustCompile("\ufffd[0-9A-F][0-9A-F]")
)

// The names below are put into the store as another gateway or a metadata put
// may leave them there; some no route of rgw-go's would create. marked is the
// text raw is listed as, and spelled is raw percent-encoded.
var _ = Describe("an admin document over bytes it cannot carry", cephtest.CheckCluster, func() {
	const raw, spelled, marked = "h\xffx", "h%FFx", "h\ufffdFFx"
	var fx *siteFixture
	setup := func(ctx context.Context, rel denc.Release) {
		GinkgoHelper()
		owner := meta.UserOwner(meta.UserID{ID: raw})
		fx = newSiteFixtureAt(ctx, rel, admin.Config{})
		for _, id := range []string{raw, spelled, "é", "n\uffff"} {
			info := meta.NewUserInfo()
			info.UserID = meta.UserID{ID: id}
			info.DisplayName = "name of " + id
			info.Email = id + "@example.com"
			ascii := "AK" + hex.EncodeToString([]byte(id))
			info.AccessKeys = map[string]meta.AccessKey{
				"AK" + id: {ID: "AK" + id, Secret: id, Active: true},
				ascii:     {ID: ascii, Secret: id, Active: true},
			}
			info.SubUsers = map[string]meta.SubUser{id: {Name: id}}
			info.TempURLKeys = map[int32]string{0: id}
			info.PlacementTags = []string{id}
			fx.store.AddUser(info)
		}
		var set tags.Set
		for _, k := range []string{raw, spelled, "é", "z"} {
			Expect(set.Add(k, "v"+k, tags.MaxBucketTags)).To(Succeed(), "key %q", k)
		}
		te, ae := denc.NewEncoder(), denc.NewEncoder()
		set.Encode(te, rel)
		acl.DefaultPolicy(owner, raw).Encode(ae, rel)
		for _, name := range []string{raw, spelled, "test"} {
			rec, err := fx.store.CreateBucket(ctx, op.CreateBucketParams{
				Name: name, Owner: owner, Zonegroup: fx.store.ZoneGroup().ID,
				Placement: meta.PlacementRule{Name: "default-placement"},
				Attrs:     map[string][]byte{meta.AttrACL: ae.Bytes(), tags.Attr: te.Bytes()},
			})
			Expect(err).NotTo(HaveOccurred())
			for _, key := range []string{raw, spelled, "é", "n\uffff"} {
				_, err := fx.store.PutObject(ctx, rec, meta.ObjKey{Name: key}, strings.NewReader("hello"), op.PutParams{Size: 5})
				Expect(err).NotTo(HaveOccurred())
			}
		}
		fx.env.UsageReader = fx.store
		fx.store.AddUsage(op.UsageRecord{
			Owner: raw, Payer: spelled, Bucket: raw, Epoch: 1789000000,
			Categories: map[string]op.UsageData{raw: {Ops: 1}, spelled: {Ops: 2}},
		})
	}
	// listNUL lists a key that holds a NUL byte in each bucket. librados' C API
	// names no such object, so the entry is all there is of it here, where
	// radosgw can write both.
	listNUL := func(ctx context.Context) {
		GinkgoHelper()
		for _, name := range []string{raw, spelled, "test"} {
			rec, err := fx.store.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			entry := rgwcls.NewDirEntry()
			entry.Key, entry.Exists = rgwcls.ObjKey{Name: "a\x00b"}, true
			pool, ns, shard := fx.store.Shard(rec, entry.Key.Name)
			fx.store.Site.PutEntry(pool, ns, shard, entry.Key.Name, entry)
		}
	}
	get := func(path string) string {
		GinkgoHelper()
		res := fx.get(path, "admin")
		b := body(res)
		Expect(res.StatusCode).To(Equal(http.StatusOK), "%s: %s", path, b)
		return b
	}
	// parsed reads doc as a strict reader does, which takes UTF-8 alone;
	// encoding/json alone would read U+FFFD for the bytes at fault.
	parsed := func(doc string, v any) {
		GinkgoHelper()
		Expect(utf8.ValidString(doc)).To(BeTrue(), "not UTF-8: %q", doc)
		Expect(json.Unmarshal([]byte(doc), v)).To(Succeed(), doc)
		Expect(jsonMark.ReplaceAllString(doc, "")).NotTo(ContainSubstring("\ufffd"), "a byte replaced and not marked")
	}

	// routes are the paths, each with a query, of the documents that answer with
	// a stored name or value.
	routes := func(ctx context.Context) []string {
		GinkgoHelper()
		paths := []string{
			"/admin/user?list",
			"/admin/user?uid=" + url.QueryEscape(raw),
			"/admin/user?uid=" + url.QueryEscape(spelled) + "&stats=true",
			"/admin/bucket?stats=false",
			"/admin/bucket?stats=true",
			"/admin/bucket?uid=" + url.QueryEscape(raw) + "&stats=true",
			"/admin/bucket?bucket=" + url.QueryEscape(raw),
			"/admin/bucket?bucket=" + url.QueryEscape(raw) + "&policy",
			"/admin/bucket?index&check-objects=true&fix=true&bucket=" + url.QueryEscape(raw),
			"/admin/usage?show-summary=true",
			"/admin/metadata/user?",
			"/admin/metadata/bucket?max-entries=10",
			"/admin/metadata/bucket.instance?",
			"/admin/metadata/user?key=" + url.QueryEscape(raw),
			"/admin/metadata/bucket?key=" + url.QueryEscape(raw),
		}
		var instances []string
		parsed(get("/admin/metadata/bucket.instance"), &instances)
		Expect(instances).To(HaveLen(3))
		for _, name := range []string{raw, spelled} {
			rec, err := fx.store.GetBucket(ctx, "", name)
			Expect(err).NotTo(HaveOccurred())
			paths = append(paths, "/admin/metadata/bucket.instance?key="+url.QueryEscape(name+":"+rec.Info.Bucket.ID))
		}
		return paths
	}
	DescribeTable("parses on every route that answers with a stored name or value",
		func(ctx SpecContext, rel denc.Release) {
			setup(ctx, rel)
			listNUL(ctx)
			for _, p := range routes(ctx) {
				By(p)
				var v any
				parsed(get(p), &v)
				for _, format := range []string{"xml", "html"} {
					By(p + " in " + format)
					doc := get(p + "&format=" + format)
					Expect(xmlElements(doc)).NotTo(BeEmpty())
					Expect(xmlMark.ReplaceAllString(doc, "")).NotTo(ContainSubstring("\ufffd"), "a byte replaced and not marked")
				}
			}
		},
		Entry("Squid", cephtest.On(denc.Squid), denc.Squid),
		Entry("Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
	)

	DescribeTable("marks the bytes of a listed name that are not UTF-8, and lists every other as radosgw writes it",
		func(ctx SpecContext, rel denc.Release) {
			setup(ctx, rel)
			listNUL(ctx)
			users := `"admin","h%FFx","` + marked + `","nocaps","n` + "\uffff" + `","é"`
			Expect(sorted(get("/admin/metadata/user"))).To(Equal(`[` + users + `]`))
			Expect(sorted(get("/admin/user?list"))).To(HavePrefix(`{"keys":[` + users + `]`))
			Expect(sorted(get("/admin/metadata/bucket"))).To(Equal(`["h%FFx","` + marked + `","test"]`))
			Expect(sorted(get("/admin/bucket"))).To(Equal(`["h%FFx","` + marked + `","test"]`))
			Expect(get("/admin/bucket?index&check-objects=true&fix=true&bucket=test")).To(ContainSubstring(
				`"objects":{"object":"a\u0000b","object":"h%FFx","object":"` + marked + `","object":"n` + "\uffff" + `","object":"é"}`))
			var stats struct {
				Tagset map[string]string `json:"tagset"`
			}
			parsed(get("/admin/bucket?bucket=test"), &stats)
			Expect(stats.Tagset).To(Equal(map[string]string{marked: "v" + marked, spelled: "v" + spelled, "é": "vé", "z": "vz"}))
		},
		Entry("Squid", cephtest.On(denc.Squid), denc.Squid),
		Entry("Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
	)

	DescribeTable("marks in XML and HTML the bytes of a listed name XML cannot carry, and no other",
		func(ctx SpecContext, rel denc.Release) {
			setup(ctx, rel)
			listNUL(ctx)
			const nonchar = "n\ufffdEF\ufffdBF\ufffdBF"
			// texts are the texts of the innermost elements named el, sorted.
			texts := func(path, el string) []string {
				GinkgoHelper()
				var out []string
				for _, m := range regexp.MustCompile("<"+el+">([^<]*)</"+el+">").FindAllStringSubmatch(get(path), -1) {
					out = append(out, m[1])
				}
				slices.Sort(out)
				return out
			}
			users := []string{"admin", "h%FFx", marked, "nocaps", nonchar, "é"}
			Expect(texts("/admin/metadata/user?format=xml", "key")).To(ConsistOf(users))
			Expect(texts("/admin/user?list&format=xml", "key")).To(ConsistOf(users))
			for _, path := range []string{"/admin/metadata/user?format=html", "/admin/user?list&format=html"} {
				var items []string
				for _, li := range texts(path, "li") {
					if name, ok := strings.CutPrefix(li, "key: "); ok {
						items = append(items, name)
					}
				}
				Expect(items).To(ConsistOf(users), path)
			}
			Expect(texts("/admin/bucket?format=xml", "bucket")).To(ConsistOf("h%FFx", marked, "test"))
			Expect(texts("/admin/bucket?format=html", "li")).To(ConsistOf("bucket: h%FFx", "bucket: "+marked, "bucket: test"))
			index := "/admin/bucket?index&check-objects=true&fix=true&bucket=test&format="
			objects := []string{"a\ufffd00b", "h%FFx", marked, nonchar, "é"}
			Expect(texts(index+"xml", "object")).To(ConsistOf(objects))
			doc := get(index + "html")
			for _, name := range objects {
				Expect(doc).To(ContainSubstring("<li>object: " + name + "</li>"))
			}
			stats := get("/admin/bucket?bucket=test&format=xml")
			Expect(stats).To(ContainSubstring(`<_escaped name="h%FFx">v` + marked + `</_escaped>`))
			Expect(stats).To(ContainSubstring(`<_escaped name="h%25FFx">v` + spelled + `</_escaped>`))
			stats = get("/admin/bucket?bucket=test&format=html")
			Expect(stats).To(ContainSubstring("<li>" + marked + ": v" + marked + "</li>"))
			Expect(stats).To(ContainSubstring("<li>" + spelled + ": v" + spelled + "</li>"))
		},
		Entry("Squid", cephtest.On(denc.Squid), denc.Squid),
		Entry("Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
	)

	// state is what the store holds of the two users, their access keys, and
	// the two buckets, and the objects of all three buckets.
	state := func(ctx context.Context) map[string]any {
		GinkgoHelper()
		st := map[string]any{}
		for _, name := range []string{raw, spelled} {
			user, err := fx.store.GetUser(ctx, meta.UserID{ID: name})
			st["user "+name] = []any{user, err}
			key := "AK" + hex.EncodeToString([]byte(name))
			holder, err := fx.store.GetUserByAccessKey(ctx, key)
			st["key "+key] = []any{holder, err}
		}
		for _, name := range []string{raw, spelled, "test"} {
			rec, err := fx.store.GetBucket(ctx, "", name)
			st["bucket "+name] = []any{rec, err}
			if err != nil {
				continue
			}
			for _, key := range []string{raw, spelled} {
				obj, err := fx.store.StatObject(ctx, rec, meta.ObjKey{Name: key})
				Expect(err).NotTo(HaveOccurred())
				st["object "+name+"/"+key] = obj.Exists
			}
		}
		return st
	}
	document := func(section string) string {
		GinkgoHelper()
		return get("/admin/metadata/" + section + "?key=h%FFx")
	}
	DescribeTable("changes no other user, bucket or object by a listed name sent back, encoded once",
		func(ctx SpecContext, method, path string, status int) {
			rel := cephlink.Release()

			setup(ctx, rel)
			var doc string
			if method == http.MethodPut && strings.HasPrefix(path, "/admin/metadata/") {
				doc = document(strings.TrimPrefix(strings.Split(path, "?")[0], "/admin/metadata/"))
			}
			// The third user in byte order is the one named raw.
			var ids []string
			parsed(get("/admin/metadata/user"), &ids)
			slices.Sort(ids)
			listed := ids[2]
			limiter := meta.NewUserInfo()
			limiter.UserID = meta.UserID{ID: "limiter"}
			Expect(limiter.Caps.AddString("ratelimit=*")).To(Succeed())
			fx.store.AddUser(limiter)
			as := "admin"
			if strings.HasPrefix(path, "/admin/ratelimit") {
				as = "limiter"
			}
			before := state(ctx)
			res := fx.requestBody(method, path+url.QueryEscape(listed), as, strings.NewReader(doc))
			Expect(res.StatusCode).To(Equal(status), "%s: %s", rel, body(res))
			Expect(state(ctx)).To(Equal(before), "%s", rel)
		},
		Entry("a metadata remove of a user", http.MethodDelete, "/admin/metadata/user?key=", 404),
		Entry("a metadata put of the user's own document", http.MethodPut, "/admin/metadata/user?update-type=always&key=", 409),
		Entry("a metadata remove of a bucket", http.MethodDelete, "/admin/metadata/bucket?key=", 404),
		Entry("a metadata put of the bucket's own document", http.MethodPut, "/admin/metadata/bucket?update-type=always&key=", 400),
		Entry("a user removal", http.MethodDelete, "/admin/user?purge-data=true&uid=", 404),
		Entry("a user change", http.MethodPost, "/admin/user?display-name=x&uid=", 404),
		Entry("a user quota", http.MethodPut, "/admin/user?quota&quota-type=user&max-objects=1&uid=", 404),
		Entry("a caps change", http.MethodPut, "/admin/user?caps&user-caps=users=read&uid=", 404),
		Entry("a key removal by user", http.MethodDelete, "/admin/user?key&access-key=AKx&uid=", 404),
		Entry("a key removal by key", http.MethodDelete, "/admin/user?key&uid=h%FFx&access-key=AK", 403),
		Entry("a subuser removal", http.MethodDelete, "/admin/user?subuser&uid=h%FFx&subuser=", 404),
		Entry("a bucket removal", http.MethodDelete, "/admin/bucket?purge-objects=true&bucket=", 404),
		Entry("a bucket quota", http.MethodPut, "/admin/bucket?quota&max-objects=1&uid=h%FFx&bucket=", 404),
		Entry("a bucket link, by bucket", http.MethodPut, "/admin/bucket?uid=admin&bucket=", 404),
		Entry("a bucket link, by user", http.MethodPut, "/admin/bucket?bucket=test&uid=", 404),
		Entry("a bucket unlink", http.MethodPost, "/admin/bucket?uid=h%FFx&bucket=", 404),
		Entry("an object removal, by object", http.MethodDelete, "/admin/bucket?object&bucket=test&object=", 404),
		Entry("an object removal, by bucket", http.MethodDelete, "/admin/bucket?object=h%FFx&bucket=", 404),
		Entry("an index fix", http.MethodGet, "/admin/bucket?index&check-objects=true&fix=true&bucket=", 404),
		Entry("a user rate limit", http.MethodPost, "/admin/ratelimit?ratelimit-scope=user&enabled=true&uid=", 404),
		Entry("a bucket rate limit", http.MethodPost, "/admin/ratelimit?ratelimit-scope=bucket&enabled=true&bucket=", 404),
	)

	DescribeTable("reaches each of a name and the text that spells it by its own bytes, encoded once, on every route",
		func(ctx SpecContext, rel denc.Release) {
			setup(ctx, rel)
			for path, display := range map[string]string{
				"/admin/metadata/user?key=h%FFx": marked, "/admin/user?uid=h%FFx": marked,
				"/admin/metadata/user?key=h%25FFx": spelled, "/admin/user?uid=h%25FFx": spelled,
			} {
				Expect(get(path)).To(ContainSubstring(`"display_name":"name of `+display+`"`), path)
			}
			for _, path := range []string{"/admin/metadata/user?key=", "/admin/user?purge-data=true&uid="} {
				setup(ctx, rel)
				res := fx.request(http.MethodDelete, path+url.QueryEscape(spelled), "admin")
				Expect(res.StatusCode).To(Equal(http.StatusOK), "%s: %s", path, body(res))
				_, err := fx.store.GetUser(ctx, meta.UserID{ID: spelled})
				Expect(err).To(MatchError(op.ErrNoSuchUser), path)
				_, err = fx.store.GetUser(ctx, meta.UserID{ID: raw})
				Expect(err).NotTo(HaveOccurred(), path)
			}
		},
		Entry("Squid", cephtest.On(denc.Squid), denc.Squid),
		Entry("Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
	)

	DescribeTable("stores the marked text of a document put back as it was read, for a value that is not UTF-8",
		func(ctx SpecContext, rel denc.Release) {
			setup(ctx, rel)
			for _, step := range []struct{ stored, after string }{
				{"é 100% a%20b", "é 100% a%20b"},
				{raw, marked},
				{spelled, spelled},
			} {
				info := meta.NewUserInfo()
				info.UserID, info.DisplayName = meta.UserID{ID: "plain"}, step.stored
				info.AccessKeys = map[string]meta.AccessKey{"plain": {ID: "plain", Secret: step.stored, Active: true}}
				fx.store.AddUser(info)
				doc := get("/admin/metadata/user?key=plain")
				res := fx.requestBody(http.MethodPut, "/admin/metadata/user?key=plain&update-type=always", "admin", strings.NewReader(doc))
				Expect(res.StatusCode).To(BeNumerically("<", 300), body(res))
				rec, err := fx.store.GetUser(ctx, meta.UserID{ID: "plain"})
				Expect(err).NotTo(HaveOccurred())
				Expect(rec.Info.DisplayName).To(Equal(step.after), "display name %q", step.stored)
				Expect(rec.Info.AccessKeys["plain"].Secret).To(Equal(step.after), "secret key %q", step.stored)
			}
		},
		Entry("Squid", cephtest.On(denc.Squid), denc.Squid),
		Entry("Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
	)

	// pages lists the buckets of the user "o" one to a page, each page after
	// the marker the last one answered, encoded once as a client encodes an
	// argument, and gives the markers too. It stops at twice the pages the
	// names need.
	pages := func(ctx context.Context, rel denc.Release, names []string) (listed, markers []string) {
		GinkgoHelper()
		fx = newSiteFixtureAt(ctx, rel, admin.Config{})
		info := meta.NewUserInfo()
		info.UserID = meta.UserID{ID: "o"}
		fx.store.AddUser(info)
		for _, name := range names {
			_, err := fx.store.CreateBucket(ctx, op.CreateBucketParams{
				Name: name, Owner: meta.UserOwner(info.UserID), Zonegroup: fx.store.ZoneGroup().ID,
				Placement: meta.PlacementRule{Name: "default-placement"},
			})
			Expect(err).NotTo(HaveOccurred())
		}
		marker := ""
		for range 2 * len(names) {
			var page struct {
				Buckets   []string `json:"buckets"`
				Truncated bool     `json:"truncated"`
				Marker    string   `json:"marker"`
			}
			parsed(get("/admin/bucket?uid=o&max-entries=1&marker="+url.QueryEscape(marker)), &page)
			listed = append(listed, page.Buckets...)
			if !page.Truncated {
				break
			}
			marker = page.Marker
			markers = append(markers, marker)
		}
		return listed, markers
	}
	DescribeTable("pages through a user's buckets by the marker it answers, whatever bytes the names hold",
		func(ctx SpecContext, names, wantListed, wantMarkers []string) {
			rel := cephlink.Release()

			listed, markers := pages(ctx, rel, names)
			Expect(listed).To(Equal(wantListed), "%s", rel)
			Expect(markers).To(HaveExactElements(wantMarkers), "%s", rel)
		},
		Entry("a name whose marked text sorts before it",
			[]string{"a", "b\xff", "c"}, []string{"a", "b\ufffdFF", "c"}, []string{"a", "/b%FF"}),
		Entry("one whose marked text sorts after the valid names that follow it",
			[]string{"a", "b\xc3x", "bА", "b中", "c"}, []string{"a", "b\ufffdC3x", "bА", "b中", "c"}, []string{"a", "/b%C3x", "bА", "b中"}),
		Entry("a lone continuation byte",
			[]string{"a", "b\x80", "bé", "c"}, []string{"a", "b\ufffd80", "bé", "c"}, []string{"a", "/b%80", "bé"}),
		Entry("such a name that holds the characters a decoding reads",
			[]string{"a", "b%41+ \xff", "b5", "c"}, []string{"a", "b%41+ \ufffdFF", "b5", "c"}, []string{"a", "/b%2541%2B+%FF", "b5"}),
		Entry("a valid name that spells a percent-encoding",
			[]string{"a", "b%41", "b5", "c"}, []string{"a", "b%41", "b5", "c"}, []string{"a", "b%41", "b5"}),
		Entry("names that hold a + and a stray %",
			[]string{"a b", "a%", "a+b", "c"}, []string{"a b", "a%", "a+b", "c"}, []string{"a b", "a%", "a+b"}),
		Entry("a name that starts as an encoded marker does",
			[]string{"/%zz", "a"}, []string{"/%zz", "a"}, []string{"/%2F%25zz"}),
	)
	It("writes the marker of a name that is not UTF-8 alike in XML and HTML", func(ctx SpecContext) {
		pages(ctx, cephlink.Release(), []string{"b\xff", "c"})
		Expect(get("/admin/bucket?uid=o&max-entries=1&format=xml")).To(ContainSubstring("<marker>/b%FF</marker>"))
		Expect(get("/admin/bucket?uid=o&max-entries=1&format=html")).To(ContainSubstring("<li>marker: /b%FF</li>"))
	})

	madeUser := func(ctx context.Context) error {
		_, err := fx.store.GetUser(ctx, meta.UserID{ID: marked})
		return err
	}
	madeSubuser := func(ctx context.Context) error {
		rec, err := fx.store.GetUser(ctx, meta.UserID{ID: raw})
		if _, ok := rec.Info.SubUsers[marked]; err == nil && !ok {
			return op.ErrNoSuchSubUser
		}
		return err
	}
	madeKey := func(ctx context.Context) error {
		_, err := fx.store.GetUserByAccessKey(ctx, marked)
		return err
	}
	madeBucket := func(ctx context.Context) error {
		_, err := fx.store.GetBucket(ctx, "", marked)
		return err
	}
	DescribeTable("creates under a listed name sent back, on the routes that create, and leaves the name listed alone",
		func(ctx SpecContext, method, path string, touched []string, made func(ctx context.Context) error) {
			rel := cephlink.Release()

			setup(ctx, rel)
			var doc string
			if strings.HasPrefix(path, "/admin/metadata/") {
				// Other keys than the ones the user listed holds.
				doc = strings.ReplaceAll(document("user"), "AK", "NK")
			}
			before := state(ctx)
			Expect(made(ctx)).NotTo(Succeed(), "%s", rel)
			res := fx.requestBody(method, path+url.QueryEscape(marked), "admin", strings.NewReader(doc))
			Expect(res.StatusCode).To(BeNumerically("<", 300), "%s: %s", rel, body(res))
			Expect(made(ctx)).To(Succeed(), "%s", rel)
			after := state(ctx)
			for k, v := range before {
				if !slices.Contains(touched, k) {
					Expect(after[k]).To(Equal(v), "%s: %s", rel, k)
				}
			}
		},
		Entry("a user create", http.MethodPut, "/admin/user?display-name=x&uid=", nil, madeUser),
		Entry("a metadata put of the user's own document", http.MethodPut, "/admin/metadata/user?key=", nil, madeUser),
		Entry("a subuser create", http.MethodPut, "/admin/user?subuser&access=read&uid=h%FFx&subuser=", []string{"user " + raw, "key AK68ff78"}, madeSubuser),
		Entry("an access key create", http.MethodPut, "/admin/user?key&secret-key=x&uid=h%FFx&access-key=", []string{"user " + raw, "key AK68ff78"}, madeKey),
		Entry("a bucket link that renames", http.MethodPut, "/admin/bucket?bucket=test&uid=h%FFx&new-bucket-name=", []string{"bucket test", "object test/" + raw, "object test/" + spelled}, madeBucket),
	)

	DescribeTable("cannot restore a user whose id is not UTF-8 from its own document",
		func(ctx SpecContext, rel denc.Release) {
			setup(ctx, rel)
			res := fx.requestBody(http.MethodPut, "/admin/metadata/user?update-type=always&key=h%FFx", "admin", strings.NewReader(document("user")))
			Expect(res.StatusCode).To(Equal(http.StatusBadRequest), body(res))
		},
		Entry("Squid", cephtest.On(denc.Squid), denc.Squid),
		Entry("Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
	)
})
