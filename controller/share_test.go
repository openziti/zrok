package controller

import (
	"testing"

	"github.com/openziti/zrok/v2/rest_model_zrok"
	"github.com/openziti/zrok/v2/rest_server_zrok/operations/share"
	"github.com/stretchr/testify/require"
)

func TestShareWithoutAuthSchemeIsCreatedAsNone(t *testing.T) {
	for _, body := range []*rest_model_zrok.ShareRequest{privateShareRequest(""), publicShareRequest("")} {
		t.Run(body.ShareMode, func(t *testing.T) {
			f := setupShareCreateFixture(t)
			body.AuthScheme = ""
			resp := f.share(body)
			require.IsType(t, &share.ShareCreated{}, resp, "logs: %v", f.logs.String())
		})
	}
}
