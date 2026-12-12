package bitbucket_cloud

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/ktrysmt/go-bitbucket"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("parseErrorStatusCode", func() {
	responseError := func(code int) error {
		return &bitbucket.UnexpectedResponseStatusError{
			Status:     fmt.Sprintf("%d %s", code, http.StatusText(code)),
			StatusCode: code,
		}
	}

	It("returns the default status code when there is no error", func() {
		Expect(parseErrorStatusCode(nil, http.StatusCreated)).To(Equal(http.StatusCreated))
	})

	DescribeTable("returns the status code of a Bitbucket response error",
		func(code int) {
			Expect(parseErrorStatusCode(responseError(code), http.StatusOK)).To(Equal(code))
			wrapped := fmt.Errorf("failed to get pull request: %w", responseError(code))
			Expect(parseErrorStatusCode(wrapped, http.StatusOK)).To(Equal(code))
		},
		Entry("400", http.StatusBadRequest),
		Entry("403", http.StatusForbidden),
		Entry("404", http.StatusNotFound),
		Entry("422", http.StatusUnprocessableEntity),
		Entry("429", http.StatusTooManyRequests),
		Entry("502", http.StatusBadGateway),
		Entry("503", http.StatusServiceUnavailable),
	)

	It("returns 500 for errors that are not Bitbucket response errors", func() {
		Expect(parseErrorStatusCode(errors.New("connection refused"), http.StatusOK)).To(Equal(http.StatusInternalServerError))
	})
})
