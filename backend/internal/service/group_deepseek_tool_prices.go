package service

import (
	"math"

	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

const DefaultDeepSeekToolPricePer1K = 5.0

// GroupDeepSeekToolPricesUpdate carries explicit admin choices through locked updates.
type GroupDeepSeekToolPricesUpdate struct {
	Search *float64
	Fetch  *float64
}

func ResolveGroupDeepSeekToolPrices(platform string, search, fetch *float64, patch *GroupDeepSeekToolPricesUpdate) (*float64, *float64, error) {
	if patch != nil {
		if patch.Search != nil {
			search = patch.Search
		}
		if patch.Fetch != nil {
			fetch = patch.Fetch
		}
	}
	normalized := [2]*float64{}
	for i, price := range []*float64{search, fetch} {
		if price == nil {
			continue
		}
		if math.IsNaN(*price) || math.IsInf(*price, 0) || *price >= 1e12 {
			return nil, nil, infraerrors.BadRequest("INVALID_DEEPSEEK_TOOL_PRICE", "DeepSeek tool prices must be finite amounts within decimal(20,8) range")
		}
		if *price < 0 {
			continue
		}
		amount := math.Round(*price*1e8) / 1e8
		if amount >= 1e12 {
			return nil, nil, infraerrors.BadRequest("INVALID_DEEPSEEK_TOOL_PRICE", "DeepSeek tool prices exceed decimal(20,8) range")
		}
		normalized[i] = &amount
	}
	if platform != PlatformDeepseek && platform != PlatformComposite {
		return nil, nil, nil
	}
	return normalized[0], normalized[1], nil
}

func (g *Group) GetDeepSeekSearchPricePer1K() float64 {
	if g == nil || g.DeepSeekSearchPricePer1K == nil {
		return DefaultDeepSeekToolPricePer1K
	}
	return *g.DeepSeekSearchPricePer1K
}

func (g *Group) GetDeepSeekFetchPricePer1K() float64 {
	if g == nil || g.DeepSeekFetchPricePer1K == nil {
		return DefaultDeepSeekToolPricePer1K
	}
	return *g.DeepSeekFetchPricePer1K
}
