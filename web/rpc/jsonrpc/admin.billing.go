package jsonrpc

import (
	"context"

	"github.com/komari-monitor/komari/internal/billing"
	"github.com/komari-monitor/komari/pkg/rpc"
)

func init() {
	RegisterWithGroupAndMeta("getBillingHistory", rpc.RoleAdmin, adminGetBillingHistory, &rpc.MethodMeta{
		Name:    "admin:getBillingHistory",
		Summary: "List archived monthly traffic billing records",
		Returns: "{ archives: MonthlyTrafficArchive[], total: number, page: number, limit: number }",
	})
}

func adminGetBillingHistory(ctx context.Context, req *rpc.JsonRpcRequest) (any, *rpc.JsonRpcError) {
	var params struct {
		ClientUUID string `json:"client_uuid"`
		CycleKey   string `json:"cycle_key"`
		Page       int    `json:"page"`
		Limit      int    `json:"limit"`
	}
	if err := req.BindParams(&params); err != nil {
		return nil, rpc.MakeError(rpc.InvalidParams, "Invalid query parameters: "+err.Error(), nil)
	}
	if params.Page < 1 {
		params.Page = 1
	}
	if params.Limit < 1 {
		params.Limit = 20
	}
	if params.Limit > 200 {
		params.Limit = 200
	}
	archives, total, err := billing.ListArchives(ctx, params.ClientUUID, params.CycleKey, params.Page, params.Limit)
	if err != nil {
		return nil, rpc.MakeError(rpc.InternalError, "Failed to list billing history: "+err.Error(), nil)
	}
	return map[string]any{
		"archives": archives,
		"total":    total,
		"page":     params.Page,
		"limit":    params.Limit,
	}, nil
}
