// SPDX-License-Identifier: AGPL-3.0-only

package dav

import "context"

// ListCollectionsForTest exposes listCollections to the external test package.
func ListCollectionsForTest(c *Client, ctx context.Context, home string) ([]Collection, error) { //nolint:revive // test helper
	return c.listCollections(ctx, home)
}
