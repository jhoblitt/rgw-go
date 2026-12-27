//go:build integration

package cli_test

import (
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/frontend"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
)

// The pieces have specs of their own (EndingWaits, and the driver's of a wait
// that ends). This one is of what serve makes of them.
var _ = Describe("a stopped rgw-go that waits for the answer to a departed client's change", cephtest.CheckCluster, func() {
	It("gives the change up, and announces it, when the drain's time is over", func(ctx SpecContext) {
		const (
			key, secret = "ALICE", "alices-secret"
			tagging     = "user.rgw.x-amz-tagging"
			unsigned    = "UNSIGNED-PAYLOAD"
			// Without the end of its waits rgw-go gives the change up 30 s after
			// the client left, so this must stay well under the 10 s between.
			margin = 6 * time.Second
		)
		site := cephsite.Stage(ctx, cephsite.Config{})
		peer := site.Gateway(ctx, map[string]string{"rgw_enable_quota_threads": "false"}, driver.Options{})
		info := meta.NewUserInfo()
		info.UserID = meta.UserID{ID: "alice"}
		info.AccessKeys = map[string]meta.AccessKey{key: {ID: key, Secret: secret, Active: true}}
		peer.AddUser(info)
		bucket := peer.AddBucket("plain", meta.UserOwner(info.UserID), nil)
		_, _, record := peer.Instance(bucket.Info.Bucket)

		watching, unwatch := context.WithCancel(context.WithoutCancel(ctx))
		watched := make(chan error, 1)
		go func() { watched <- peer.Run(watching) }()
		DeferCleanup(func() {
			unwatch()
			Eventually(watched).WithTimeout(10 * time.Second).Should(Receive())
		})

		dir := GinkgoT().TempDir()
		library, hold := filepath.Join(dir, "holdanswer.so"), filepath.Join(dir, "hold")
		out, err := exec.CommandContext(ctx, "gcc", "-shared", "-fPIC", "-O2", "-Wall", "-Wextra", "-Werror", "-o", library, "testdata/holdanswer.c").CombinedOutput() //nolint:gosec // the spec's own library
		Expect(err).NotTo(HaveOccurred(), "%s", out)
		addr := freeAddr(ctx)
		s := cephtest.StartRGWGo(cephtest.Radosgw, slices.Concat([]string{
			"--foreground", "--name=" + cephtest.RunClient(), "-c", cephtest.Conf(),
			"--default-log-to-stderr=true", "--default-err-to-stderr=true", "--rgw-frontends=beast endpoint=" + addr,
		}, site.Args()), "RGW_GO_LOG_LEVEL=debug", "LD_PRELOAD="+library, "HOLD_ANSWER_WHILE="+hold, "HOLD_ANSWER_TO="+record)
		letGo := func() { Expect(os.RemoveAll(hold)).To(Succeed()) }
		DeferCleanup(letGo) // before the stop, which waits for the answer

		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		tag := func(ctx context.Context, value string) (int, error) {
			body := `<Tagging xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><TagSet><Tag><Key>is</Key><Value>` + value + `</Value></Tag></TagSet></Tagging>`
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://"+addr+"/plain?tagging", strings.NewReader(body))
			if err != nil {
				return 0, err
			}
			req.Header.Set("X-Amz-Content-Sha256", unsigned)
			if err = signtest.Sign(ctx, req, aws.Credentials{AccessKeyID: key, SecretAccessKey: secret}, unsigned, "us-east-1"); err != nil {
				return 0, err
			}
			resp, err := client.Do(req)
			if err != nil {
				return 0, err
			}
			return resp.StatusCode, resp.Body.Close()
		}
		// seen is the bucket's tag as the peer, which caches the record, has it.
		seen := func(g Gomega) string {
			rec, err := peer.GetBucket(ctx, "", "plain")
			g.Expect(err).NotTo(HaveOccurred())
			for _, value := range []string{"old", "new"} {
				if strings.Contains(string(rec.Attrs[tagging]), value) {
					return value
				}
			}
			return ""
		}
		Eventually(ctx, func() (int, error) { return tag(ctx, "old") }).WithPolling(250 * time.Millisecond).Should(Equal(http.StatusOK))
		Eventually(ctx, seen).WithPolling(10 * time.Millisecond).Should(Equal("old"))

		Expect(os.WriteFile(hold, nil, 0o600)).To(Succeed())
		departing, leave := context.WithCancel(ctx)
		defer leave()
		left := make(chan error, 1)
		go func() {
			_, err := tag(departing, "new")
			left <- err
		}()
		Eventually(ctx, hold+".held").WithPolling(10 * time.Millisecond).Should(BeAnExistingFile())
		leave()
		Eventually(ctx, left).Should(Receive(MatchError(context.Canceled)))
		s.Signal(syscall.SIGTERM)
		stopped := time.Now()

		Eventually(ctx, seen).WithTimeout(frontend.DrainTimeout + margin).WithPolling(20 * time.Millisecond).Should(Equal("new"))
		Expect(time.Since(stopped)).To(BeNumerically(">=", frontend.DrainTimeout-time.Second), "it had the drain to be answered in")
		letGo()
		Eventually(ctx, s).Should(gexec.Exit())
	}, NodeTimeout(3*time.Minute), GracePeriod(time.Second))
})
