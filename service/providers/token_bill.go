package providers

import (
	"context"
	"easytv-api/model"
	"easytv-api/service"
	"errors"
	"net/http"
	"net/url"
)

func (p *EasyAPIProvider) WithTokenMeter(m *service.TokenMeter) service.GenerationProvider {
	clone := *p
	clone.meter = m
	return &clone
}
func (p *EasyAPIProvider) TokenBill(ctx context.Context, id, name string) (model.TokenReceipt, error) {
	var invoice struct {
		Data struct {
			ID     string   `json:"id"`
			Model  string   `json:"model"`
			Cost   *float64 `json:"total_cost"`
			Quota  *int64   `json:"quota"`
			Input  int64    `json:"tokens_prompt"`
			Output int64    `json:"tokens_completion"`
			Cached int64    `json:"native_tokens_cached"`
			Write  int64    `json:"native_tokens_cache_write"`
		} `json:"data"`
	}
	var empty model.TokenReceipt
	if err := p.callContext(ctx, http.MethodGet, "/v1/generation?id="+url.QueryEscape(id), nil, &invoice); err != nil {
		return empty, err
	}
	d := invoice.Data
	if id == "" || d.ID != id || d.Model != name || d.Cost == nil || *d.Cost < 0 || d.Quota == nil || *d.Quota < 0 || (*d.Cost == 0) != (*d.Quota == 0) {
		return empty, errors.New("网关账单不匹配")
	}
	return model.TokenReceipt{RequestID: id, Model: name, USD: *d.Cost, Input: d.Input, Output: d.Output, Cached: d.Cached, CacheWrite: d.Write}, nil
}
