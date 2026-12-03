package service

import "context"

func (s *adminServiceImpl) deepSeekCyberCatalogEligible(ctx context.Context, groupID int64, group *Group, sourceGroupIDs ...int64) (bool, error) {
	if s.accountRepo == nil {
		return false, nil
	}
	if len(sourceGroupIDs) > 0 {
		accountIDs, err := s.groupRepo.GetAccountIDsByGroupIDs(ctx, sourceGroupIDs)
		if err != nil {
			return false, err
		}
		accounts, err := s.accountRepo.GetByIDs(ctx, accountIDs)
		if err != nil {
			return false, err
		}
		for _, account := range accounts {
			if deepSeekCyberCatalogAccountEligible(account, group) {
				return true, nil
			}
		}
		return false, nil
	}
	accounts, err := s.accountRepo.ListByGroup(ctx, groupID)
	if err != nil {
		return false, err
	}
	for i := range accounts {
		if deepSeekCyberCatalogAccountEligible(&accounts[i], group) {
			return true, nil
		}
	}
	return false, nil
}

func deepSeekCyberCatalogAccountEligible(account *Account, group *Group) bool {
	if account.Platform != PlatformOpenAI && account.Platform != PlatformAnthropic && account.Platform != PlatformDeepseek {
		return false
	}
	if group.Platform != PlatformComposite && account.Platform != group.Platform {
		return false
	}
	if group.RequireOAuthOnly && groupSupportsOAuthOnlyFilter(group.Platform) && account.Type == AccountTypeAPIKey {
		return false
	}
	return account.IsModelSupported("deepseek-flash-cyber")
}
