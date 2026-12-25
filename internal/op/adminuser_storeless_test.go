package op_test

import (
	"context"
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("admin user ops", func() {
	Describe("security", func() {
		// The driver takes keys and emails out of its errors' text, so a cluster
		// shows a lost mask by the chain alone (adminuser_test.go).
		DescribeTable("masks a user store's error, which can name an access key or an email, down to its S3 error", storeless.Spec,
			func(cause, want error) {
				failed := fmt.Errorf("writing users.keys/AKIASECRETHOLDER of users.email/secret.person@acme.example: %w", cause)
				Expect(failed.Error()).To(And(ContainSubstring("AKIASECRETHOLDER"), ContainSubstring("secret.person@acme.example")))
				err := op.StoreErrForTest(failed)
				Expect(err).To(MatchError(want))
				Expect(err).NotTo(MatchError(failed), "the chain is dropped, not only its text")
				for _, text := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err)} {
					Expect(text).NotTo(Or(ContainSubstring("AKIASECRETHOLDER"), ContainSubstring("secret.person")))
				}
			},
			Entry("one that wraps an S3 error", op.ErrConcurrentModification, op.ErrConcurrentModification),
			Entry("one that wraps none", errors.New("rados: input/output error"), op.ErrInternalError),
			Entry("one of a context that ended", context.DeadlineExceeded, op.ErrRequestTimedOut),
		)
	})
})
