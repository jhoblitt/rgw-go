//go:build integration

package cli_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsmiddleware "github.com/aws/aws-sdk-go-v2/aws/middleware"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	"github.com/onsi/gomega/gexec"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cls/gc"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/frontend"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// serveManifest is the part of populate.sh's manifest.json these specs read:
// the realm, zonegroup and zone Rook created, and the users and buckets
// populate.sh wrote.
type serveManifest struct {
	Realm, Zonegroup, Zone string
	Users                  []manifestUser
	Buckets                []struct{ Name, Owner string }
}

// manifestUser is a user populate.sh created, with its S3 keys.
type manifestUser struct {
	UID       string `json:"uid"`
	Tenant    string `json:"tenant"`
	AccessKey string `json:"access_key"`
	SecretKey string `json:"secret_key"`
}

// emptyListing is radosgw's answer to an anonymous GET /, Rook's probe.
const emptyListing = `<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` +
	`<Owner><ID>anonymous</ID></Owner><Buckets></Buckets></ListAllMyBucketsResult>`

// freeAddr is a loopback address whose port was free a moment ago.
func freeAddr(ctx context.Context) string {
	GinkgoHelper()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	addr := ln.Addr().String()
	Expect(ln.Close()).To(Succeed())
	return addr
}

// fetch sends method to url and returns the response with its body read.
func fetch(ctx context.Context, c *http.Client, method, url string, h http.Header) (*http.Response, string, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, "", err
	}
	maps.Copy(req.Header, h)
	resp, err := c.Do(req)
	if err != nil {
		return nil, "", err
	}
	body, err := io.ReadAll(resp.Body)
	return resp, string(body), errors.Join(err, resp.Body.Close())
}

// metricLine is series's sample line in a text-format scrape, "" when the
// scrape has none.
func metricLine(scrape, series string) string {
	for l := range strings.Lines(scrape) {
		if strings.HasPrefix(l, series+" ") {
			return strings.TrimSuffix(l, "\n")
		}
	}
	return ""
}

// writeSelfSigned writes a self-signed certificate for 127.0.0.1 and its key
// to one PEM file, as Rook lays a TLS secret out for radosgw, and returns
// the certificate.
func writeSelfSigned(path string) *x509.Certificate {
	GinkgoHelper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "rgw-go"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	Expect(err).NotTo(HaveOccurred())
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	Expect(err).NotTo(HaveOccurred())
	out := slices.Concat(
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
	Expect(os.WriteFile(path, out, 0o600)).To(Succeed())
	cert, err := x509.ParseCertificate(der)
	Expect(err).NotTo(HaveOccurred())
	return cert
}

// The binaries cephtest.StartRGWGo built outlive every spec, so the suite
// removes them once it ends.
var _ = AfterSuite(func() { cephtest.RemoveRGWGoBuilds() })

var _ = Describe("serve against a cluster", Label("integration"), Ordered, func() {
	var (
		conf    string
		m       serveManifest
		release string
		client  *http.Client
		cluster radosclient.Cluster
	)

	BeforeAll(func(ctx SpecContext) {
		conf = cephtest.Conf()
		cephtest.ReadManifest(conf, &m)
		Expect(m.Zone).NotTo(BeEmpty(), "manifest.json names the zone")

		var err error
		cluster, err = goceph.Connect(ctx, goceph.Config{ConfigFile: conf})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(cluster.Close()).To(Succeed()) })
		name, err := cluster.RequiredOSDRelease(ctx)
		Expect(err).NotTo(HaveOccurred())
		rel, ok := denc.ClusterRelease(ctx, name)
		Expect(ok).To(BeTrue(), "required osd release %q", name)
		release = rel.String()

		client = &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	})

	// stop ends s as Rook ends radosgw, with SIGTERM, and kills it, failing
	// the spec, only when it has not exited a minute past the drain. A
	// gateway killed during a gc pass leaves the shard it holds locked for
	// rgw_gc_processor_max_time, an hour by default, and every gc processor
	// skips that shard until then; one killed during a lifecycle pass leaves
	// its shards locked for rgw_lc_lock_max_time.
	stop := func(s *gexec.Session) {
		GinkgoHelper()
		defer s.Kill()
		s.Terminate()
		Eventually(s).WithTimeout(frontend.DrainTimeout+time.Minute).WithPolling(100*time.Millisecond).
			Should(gexec.Exit(), "rgw-go outlived SIGTERM and is killed")
	}

	// start runs rgw-go named radosgw, which takes its whole command line as
	// ceph's, with Rook's argv shape, frontends as its rgw_frontends and
	// metricsAddr as RGW_GO_METRICS_ADDR, and stops it when the spec or
	// container that started it ends, unless it has exited.
	start := func(frontends, metricsAddr string, extra ...string) *gexec.Session {
		GinkgoHelper()
		args := slices.Concat([]string{
			"--foreground", "--name=client.admin", "-c", conf,
			"--default-log-to-stderr=true", "--default-err-to-stderr=true",
			"--rgw-frontends=" + frontends,
			"--rgw-realm=" + m.Realm, "--rgw-zonegroup=" + m.Zonegroup, "--rgw-zone=" + m.Zone,
		}, extra)
		return cephtest.StartRGWGo(cephtest.Radosgw, args, "RGW_GO_METRICS_ADDR="+metricsAddr, "RGW_GO_LOG_LEVEL=debug")
	}

	// probe waits for base to answer Rook's probe.
	probe := func(ctx context.Context, c *http.Client, base string) {
		GinkgoHelper()
		Eventually(func(g Gomega) {
			resp, body, err := fetch(ctx, c, http.MethodGet, base+"/", nil)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(resp.StatusCode).To(Equal(http.StatusOK))
			g.Expect(body).To(Equal(emptyListing))
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(250 * time.Millisecond).Should(Succeed())
	}

	// alice is the manifest's untenanted user, who owns plain.
	alice := func() manifestUser {
		GinkgoHelper()
		i := slices.IndexFunc(m.Users, func(u manifestUser) bool { return u.Tenant == "" && u.UID == "alice" })
		Expect(i).To(BeNumerically(">=", 0), "the manifest lists no user alice")
		return m.Users[i]
	}

	// s3Client signs as u, path-style, against base.
	s3Client := func(base string, u manifestUser) *awss3.Client {
		return awss3.New(awss3.Options{
			Region:           "us-east-1",
			BaseEndpoint:     aws.String(base),
			UsePathStyle:     true,
			Credentials:      credentials.NewStaticCredentialsProvider(u.AccessKey, u.SecretKey, ""),
			HTTPClient:       client,
			RetryMaxAttempts: 1,
		})
	}

	// presignListBuckets presigns u's GET / on base for 300 seconds over
	// UNSIGNED-PAYLOAD, as aws-sdk-go-v2's S3 presign client signs the
	// operations it presigns; it has no PresignListBuckets.
	presignListBuckets := func(ctx context.Context, base string, u manifestUser) string {
		GinkgoHelper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/?X-Amz-Expires=300", nil)
		Expect(err).NotTo(HaveOccurred())
		signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
		creds := aws.Credentials{AccessKeyID: u.AccessKey, SecretAccessKey: u.SecretKey}
		presigned, _, err := signer.PresignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", time.Now())
		Expect(err).NotTo(HaveOccurred())
		return presigned
	}

	Context("on a plain endpoint with the metrics listener", Ordered, func() {
		var base, metricsBase string

		BeforeAll(func(ctx SpecContext) {
			addr, maddr := freeAddr(ctx), freeAddr(ctx)
			start("beast endpoint="+addr, maddr)
			base, metricsBase = "http://"+addr, "http://"+maddr
			probe(ctx, client, base)
		})

		It("answers Rook's probe with the empty listing, its request id and Server header", func(ctx SpecContext) {
			resp, body, err := fetch(ctx, client, http.MethodGet, base+"/", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(body).To(Equal(emptyListing))
			Expect(resp.Header.Get("x-amz-request-id")).To(MatchRegexp(`^tx[0-9a-f]{21}-[0-9a-f]{10}-[0-9]+-%s$`, regexp.QuoteMeta(m.Zone)))
			Expect(resp.Header.Get("Server")).To(Equal("Ceph Object Gateway (" + release + ")"))
		})

		It("answers 501 NotImplemented for an op it does not serve yet, a bucket's GetBucketRequestPayment", func(ctx SpecContext) {
			resp, body, err := fetch(ctx, client, http.MethodGet, base+"/plain?requestPayment", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusNotImplemented))
			Expect(body).To(ContainSubstring("<Code>NotImplemented</Code>"))
			Expect(body).To(ContainSubstring("<BucketName>plain</BucketName>"))
			Expect(body).To(MatchRegexp(`<HostId>[0-9]+-%s-%s</HostId>`, regexp.QuoteMeta(m.Zone), regexp.QuoteMeta(m.Zonegroup)))
		})

		It("answers 403 InvalidAccessKeyId for a signed request with a key the cluster has never seen", func(ctx SpecContext) {
			h := http.Header{
				"Authorization": {"AWS4-HMAC-SHA256 Credential=AKNOBODY/20150830/us-east-1/s3/aws4_request, " +
					"SignedHeaders=host;x-amz-date, Signature=" + strings.Repeat("0", 64)},
				"X-Amz-Date": {time.Now().UTC().Format("20060102T150405Z")},
			}
			resp, body, err := fetch(ctx, client, http.MethodGet, base+"/", h)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			Expect(body).To(ContainSubstring("<Code>InvalidAccessKeyId</Code>"))
		})

		It("lists a user's buckets, with the user as their owner, for its SigV4-signed GET /", func(ctx SpecContext) {
			u := alice()
			out, err := s3Client(base, u).ListBuckets(ctx, &awss3.ListBucketsInput{})
			Expect(err).NotTo(HaveOccurred())
			Expect(awsmiddleware.GetRawResponse(out.ResultMetadata)).To(HaveField("StatusCode", http.StatusOK))
			Expect(aws.ToString(out.Owner.ID)).To(Equal(u.UID))
			var owned, listed []string
			for _, b := range m.Buckets {
				if b.Owner == u.UID {
					owned = append(owned, b.Name)
				}
			}
			for _, b := range out.Buckets {
				listed = append(listed, aws.ToString(b.Name))
			}
			Expect(listed).To(ConsistOf(owned), "the buckets populate.sh created for %s", u.UID)
		})

		It("answers 200 for a presigned GET /", func(ctx SpecContext) {
			u := alice()
			resp, body, err := fetch(ctx, client, http.MethodGet, presignListBuckets(ctx, base, u), nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK), body)
			Expect(body).To(ContainSubstring("<Owner><ID>" + u.UID + "</ID>"))
		})

		It("answers 403 SignatureDoesNotMatch for a presigned GET / whose signature is changed", func(ctx SpecContext) {
			signed := presignListBuckets(ctx, base, alice())
			presigned, err := url.Parse(signed)
			Expect(err).NotTo(HaveOccurred())
			sig := presigned.Query().Get("X-Amz-Signature")
			Expect(sig).To(HaveLen(64), "the presigned URL's X-Amz-Signature")
			changed := sig[:63] + "0"
			if sig[63] == '0' {
				changed = sig[:63] + "1"
			}
			tampered := strings.Replace(signed, "X-Amz-Signature="+sig, "X-Amz-Signature="+changed, 1)
			Expect(tampered).NotTo(Equal(signed))
			resp, body, err := fetch(ctx, client, http.MethodGet, tampered, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
			Expect(body).To(ContainSubstring("<Code>SignatureDoesNotMatch</Code>"))
		})

		It("answers 405 for POST /", func(ctx SpecContext) {
			resp, _, err := fetch(ctx, client, http.MethodPost, base+"/", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusMethodNotAllowed))
		})

		It("serves the request and RADOS metrics and the heap profile", func(ctx SpecContext) {
			const inFlight = `rgw_go_rados_ops_in_flight{mode="callback"}`
			// A request is answered before the middleware counts it and before
			// the limiter releases its operations, and the gc worker's first
			// pass over the gc shards starts with serve, so any one scrape can
			// miss the count or catch the gauge above 0. Once they drain the
			// gauge is exactly 0: an operation never released holds it above 0
			// on every scrape, one never counted takes it below.
			settled := func() {
				GinkgoHelper()
				Eventually(func(g Gomega) string {
					resp, scrape, err := fetch(ctx, client, http.MethodGet, metricsBase+"/metrics", nil)
					g.Expect(err).NotTo(HaveOccurred())
					g.Expect(resp.StatusCode).To(Equal(http.StatusOK))
					g.Expect(scrape).To(ContainSubstring(`rgw_go_requests_total{op="list_buckets",status="2xx"}`))
					return metricLine(scrape, inFlight)
				}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(100 * time.Millisecond).
					Should(Equal(inFlight + " 0"))
			}
			settled()

			// A gauge that never moves reads 0 as well, so the spec also holds
			// a request's reads in flight. While the OSD map carries the pause
			// flags, librados's objecter keeps back every read and write it is
			// handed (Objecter::target_should_be_paused, src/osdc/Objecter.cc
			// at v19.2.6 and v20.2.4), and the limiter counts them until the
			// unpause lets them complete; every client of the cluster stalls
			// meanwhile. librados picks up a map change lazily, so a request
			// rgw-go answers before it has the paused map is sent again.
			osd := func(ctx context.Context, prefix string) {
				GinkgoHelper()
				out, status, err := cluster.MonCommand(ctx, []byte(`{"prefix":"`+prefix+`"}`))
				Expect(err).NotTo(HaveOccurred(), "%s: %s %s", prefix, status, out)
			}
			osd(ctx, "osd pause")
			DeferCleanup(func(ctx SpecContext) { osd(ctx, "osd unpause") })
			u := alice()
			var listing chan error
			Eventually(func(g Gomega) string {
				if listing == nil {
					answer := make(chan error, 1)
					go func() {
						_, err := s3Client(base, u).ListBuckets(ctx, &awss3.ListBucketsInput{})
						answer <- err
					}()
					listing = answer
				}
				_, scrape, err := fetch(ctx, client, http.MethodGet, metricsBase+"/metrics", nil)
				g.Expect(err).NotTo(HaveOccurred())
				select {
				case listErr := <-listing:
					listing = nil
					g.Expect(listErr).NotTo(HaveOccurred(), "ListBuckets")
					return "ListBuckets answered before rgw-go had the paused map"
				default:
					return metricLine(scrape, inFlight)
				}
			}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(100*time.Millisecond).
				Should(MatchRegexp(`^%s [1-9][0-9]*$`, regexp.QuoteMeta(inFlight)), "the gauge while a ListBuckets is held")

			osd(ctx, "osd unpause")
			var err error
			Eventually(listing).WithTimeout(time.Minute).WithPolling(100 * time.Millisecond).Should(Receive(&err))
			Expect(err).NotTo(HaveOccurred(), "the held ListBuckets")
			settled()

			resp, body, err := fetch(ctx, client, http.MethodGet, metricsBase+"/debug/pprof/heap?debug=1", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.StatusCode).To(Equal(http.StatusOK))
			Expect(body).To(HavePrefix("heap profile:"))
		})
	})

	It("answers Rook's probe over TLS with the certificate and key in one file", func(ctx SpecContext) {
		cert := filepath.Join(GinkgoT().TempDir(), "rgw-cert.pem")
		roots := x509.NewCertPool()
		roots.AddCert(writeSelfSigned(cert))
		addr := freeAddr(ctx)
		start("beast ssl_endpoint="+addr+" ssl_certificate="+cert, "")
		// rgw-probe.sh skips verification; trusting the one certificate
		// written also shows it is the one served.
		tlsClient := &http.Client{Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12},
		}}
		probe(ctx, tlsClient, "https://"+addr)
	})

	It("finishes a request inside its handler when SIGTERM arrives, then exits 0 within the drain", func(ctx SpecContext) {
		addr, maddr := freeAddr(ctx), freeAddr(ctx)
		s := start("beast endpoint="+addr, maddr)
		probe(ctx, client, "http://"+addr)

		// A CPU profile holds its request in the handler for the seconds it
		// asks for.
		type answer struct {
			resp *http.Response
			body string
			err  error
		}
		held := make(chan answer, 1)
		go func() {
			resp, body, err := fetch(ctx, client, http.MethodGet, "http://"+maddr+"/debug/pprof/profile?seconds=3", nil)
			held <- answer{resp, body, err}
		}()
		Eventually(func(g Gomega) {
			_, stacks, err := fetch(ctx, client, http.MethodGet, "http://"+maddr+"/debug/pprof/goroutine?debug=2", nil)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(stacks).To(ContainSubstring("net/http/pprof.Profile("))
		}).WithContext(ctx).WithTimeout(10 * time.Second).WithPolling(50 * time.Millisecond).Should(Succeed())

		s.Signal(syscall.SIGTERM)
		var a answer
		Eventually(held).WithTimeout(frontend.DrainTimeout).WithPolling(100 * time.Millisecond).Should(Receive(&a))
		Expect(a.err).NotTo(HaveOccurred())
		Expect(a.resp.StatusCode).To(Equal(http.StatusOK))
		Expect(a.body).NotTo(BeEmpty(), "the profile")
		Eventually(s).WithTimeout(frontend.DrainTimeout).WithPolling(100 * time.Millisecond).Should(gexec.Exit(0))
	})

	It("keeps serving on SIGHUP and SIGUSR1, as radosgw does, and stops on SIGTERM", func(ctx SpecContext) {
		addr := freeAddr(ctx)
		s := start("beast endpoint="+addr, "")
		probe(ctx, client, "http://"+addr)

		s.Signal(syscall.SIGHUP)
		Eventually(s.Err).WithTimeout(10 * time.Second).WithPolling(50 * time.Millisecond).
			Should(gbytes.Say(`"msg":"ignoring signal","signal":"hangup"`))
		s.Signal(syscall.SIGUSR1)
		Eventually(s.Err).WithTimeout(10 * time.Second).WithPolling(50 * time.Millisecond).
			Should(gbytes.Say(`"msg":"ignoring signal","signal":"user defined signal 1"`))
		probe(ctx, client, "http://"+addr)
		Expect(s.ExitCode()).To(Equal(-1), "still running")

		s.Signal(syscall.SIGTERM)
		Eventually(s).WithTimeout(frontend.DrainTimeout).WithPolling(100 * time.Millisecond).Should(gexec.Exit(0))
	})

	// openStore opens the zone's store as a gateway does, for its pools and
	// options.
	openStore := func(ctx context.Context) (radosclient.Cluster, *cephconf.Options, *driver.Store) {
		GinkgoHelper()
		c, err := goceph.Connect(ctx, goceph.Config{ConfigFile: conf, Args: []string{
			"--rgw-realm=" + m.Realm, "--rgw-zonegroup=" + m.Zonegroup, "--rgw-zone=" + m.Zone,
		}})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(c.Close()).To(Succeed()) })
		opts := cephconf.NewOptions(c)
		store, err := driver.Open(ctx, c, opts, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(store.Close()).To(Succeed()) })
		return c, opts, store
	}

	// stopInPass starts rgw-go with extra, stops it once it logs pass, a
	// background worker's first pass, and expects it to leave none of oids in
	// at locked under lock.
	stopInPass := func(ctx context.Context, c radosclient.Cluster, at meta.Pool, oids []string, lock, pass string, extra ...string) {
		GinkgoHelper()
		pool, err := c.Pool(ctx, at.Name, at.NS)
		Expect(err).NotTo(HaveOccurred())
		defer func() { Expect(pool.Close()).To(Succeed()) }()
		lockers := func(g Gomega) []string {
			var held []string
			for _, oid := range oids {
				ls, err := pool.ListLockers(ctx, oid, lock)
				if errors.Is(err, radosclient.ErrNotFound) {
					continue // a shard nothing has written yet
				}
				g.Expect(err).NotTo(HaveOccurred(), "listing %s's %s lockers", oid, lock)
				for _, l := range ls {
					held = append(held, oid+" by "+l.Client+" "+l.Cookie)
				}
			}
			return held
		}
		before := lockers(Default)

		s := start("beast endpoint="+freeAddr(ctx), "", extra...)
		// The worker's first pass starts with serve, so the stop lands in it.
		Eventually(s.Err).WithTimeout(time.Minute).WithPolling(5 * time.Millisecond).
			Should(gbytes.Say(regexp.QuoteMeta(`"msg":"` + pass + `"`)))
		stop(s)

		// Another processor holds a shard only for its pass.
		Eventually(func(g Gomega) []string {
			return slices.DeleteFunc(lockers(g), func(l string) bool { return slices.Contains(before, l) })
		}).WithContext(ctx).WithTimeout(10*time.Second).WithPolling(time.Second).
			Should(BeEmpty(), "shards locked after rgw-go stopped")
		Expect(s).To(gexec.Exit(0))
	}

	It("leaves no gc shard locked when SIGTERM stops its first gc pass", func(ctx SpecContext) {
		c, opts, store := openStore(ctx)
		n, err := opts.Int64("rgw_gc_max_objs")
		Expect(err).NotTo(HaveOccurred())
		oids := make([]string, n)
		for i := range oids {
			oids[i] = gc.ShardOID(i)
		}
		stopInPass(ctx, c, store.ZoneParams().GCPool, oids, "gc_process", "garbage collection: start")
	})

	It("leaves no lifecycle shard locked when SIGTERM stops its first lifecycle pass", func(ctx SpecContext) {
		c, opts, store := openStore(ctx)
		n, err := opts.Int64("rgw_lc_max_objs")
		Expect(err).NotTo(HaveOccurred())
		oids := make([]string, n)
		for i := range oids {
			oids[i] = "lc." + strconv.Itoa(i)
		}
		// The leak takes a stop that lands while a shard's lock is in
		// flight, as about three in four do, so the spec stops five.
		for range 5 {
			stopInPass(ctx, c, store.ZoneParams().LCPool, oids, "lc_process", "lifecycle: start",
				"--rgw-lifecycle-work-time=00:00-23:59")
		}
	})

	It("answers 405 on / and serves the admin API when rgw_enable_apis leaves S3 out", func(ctx SpecContext) {
		addr := freeAddr(ctx)
		start("beast endpoint="+addr, "", "--rgw-enable-apis=swift,admin")
		Eventually(func(g Gomega) {
			resp, body, err := fetch(ctx, client, http.MethodGet, "http://"+addr+"/", nil)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(resp.StatusCode).To(Equal(http.StatusMethodNotAllowed))
			g.Expect(body).To(ContainSubstring("<Code>MethodNotAllowed</Code>"))
		}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(250 * time.Millisecond).Should(Succeed())

		// An anonymous identity holds no info cap: AccessDenied, in the
		// admin handlers' default format.
		resp, body, err := fetch(ctx, client, http.MethodGet, "http://"+addr+"/admin/info", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(resp.StatusCode).To(Equal(http.StatusForbidden))
		Expect(resp.Header.Get("Content-Type")).To(Equal("application/json"))
		Expect(body).To(MatchRegexp(`^\{"Code":"AccessDenied","Message":"","RequestId":"tx[0-9a-f]{21}-[0-9a-f]{10}-[0-9]+-%s","HostId":"[0-9]+-%s-%s"\}$`,
			regexp.QuoteMeta(m.Zone), regexp.QuoteMeta(m.Zone), regexp.QuoteMeta(m.Zonegroup)))
	})
})
