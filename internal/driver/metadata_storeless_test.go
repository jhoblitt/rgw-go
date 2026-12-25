package driver_test

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"

	"github.com/jhoblitt/rgw-go/internal/op"
)

// docOf is e's Doc as the document type T.
func docOf[T any](e op.MetadataEntry) T {
	GinkgoHelper()
	d, ok := e.Doc.(T)
	if !ok {
		Fail(fmt.Sprintf("the entry's document is %T", e.Doc))
	}
	return d
}
