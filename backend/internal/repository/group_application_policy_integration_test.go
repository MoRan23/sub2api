//go:build integration

package repository

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
)

func TestGroupApplicationPoliciesExcludeDeletedGroupsAndPreserveHistory(t *testing.T) {
	ctx := context.Background()
	groups := newGroupRepositoryWithSQL(integrationEntClient, integrationDB)
	applications := NewGroupApplicationRepository(integrationDB)
	user := mustCreateUser(t, integrationEntClient, &service.User{})
	groupIDs := make([]int64, 0, 3)
	attachmentIDs := make([]int64, 0, 3)
	t.Cleanup(func() {
		for _, id := range groupIDs {
			_, err := integrationDB.ExecContext(ctx, "DELETE FROM group_applications WHERE group_id=$1", id)
			require.NoError(t, err)
			_, err = integrationDB.ExecContext(ctx, "DELETE FROM group_application_policies WHERE group_id=$1", id)
			require.NoError(t, err)
			_, err = integrationDB.ExecContext(ctx, "DELETE FROM groups WHERE id=$1", id)
			require.NoError(t, err)
		}
		for _, id := range attachmentIDs {
			_, err := integrationDB.ExecContext(ctx, "DELETE FROM group_application_attachments WHERE id=$1", id)
			require.NoError(t, err)
		}
		_, err := integrationDB.ExecContext(ctx, "DELETE FROM users WHERE id=$1", user.ID)
		require.NoError(t, err)
	})

	for index, enabled := range []bool{true, true, false} {
		group := &service.Group{
			Name:     fmt.Sprintf("application-policy-%d-%d", time.Now().UnixNano(), index),
			Platform: service.PlatformOpenAI, Status: service.StatusActive, RateMultiplier: 1,
			IsExclusive: true, SubscriptionType: service.SubscriptionTypeStandard,
		}
		require.NoError(t, groups.Create(ctx, group))
		groupIDs = append(groupIDs, group.ID)
		pdf := []byte("%PDF-1.7\npolicy fixture")
		policy, err := applications.SavePolicy(ctx, &service.GroupApplicationPolicy{
			GroupID: group.ID, Enabled: enabled, ReplyPhrase: "CONFIRM",
			Templates: service.DefaultGroupApplicationTemplates(),
		}, &service.GroupApplicationAttachment{
			Filename: "agreement.pdf", ContentType: "application/pdf", ByteSize: int64(len(pdf)), Data: pdf,
			SHA256: "0000000000000000000000000000000000000000000000000000000000000000",
		}, user.ID)
		require.NoError(t, err)
		require.NotNil(t, policy.AttachmentID)
		attachmentIDs = append(attachmentIDs, *policy.AttachmentID)
	}

	before, err := applications.ListPolicies(ctx)
	require.NoError(t, err)
	beforeIDs := make([]int64, 0, len(before))
	for _, policy := range before {
		beforeIDs = append(beforeIDs, policy.GroupID)
	}
	require.Subset(t, beforeIDs, groupIDs)

	application, err := applications.CreateApplication(ctx, &service.GroupApplication{
		UserID: user.ID, GroupID: groupIDs[0], ContactEmail: "applicant@example.com", Reason: "access", Locale: "en",
	})
	require.NoError(t, err)
	_, err = applications.Approve(ctx, application.ID, user.ID, service.GroupApplicationMailJob{
		Kind: service.GroupApplicationMailApproval, Recipient: application.ContactEmail,
		Subject: "Approval", HTMLBody: "<p>Confirm</p>",
		MessageID:      fmt.Sprintf("<policy-history-%d@example.com>", application.ID),
		RequiredStatus: service.GroupApplicationStatusAwaitingReply,
	})
	require.NoError(t, err)
	_, err = groups.DeleteCascade(ctx, groupIDs[0])
	require.NoError(t, err)

	after, err := applications.ListPolicies(ctx)
	require.NoError(t, err)
	afterIDs := make([]int64, 0, len(after))
	for _, policy := range after {
		afterIDs = append(afterIDs, policy.GroupID)
		if policy.GroupID == groupIDs[2] {
			require.False(t, policy.Enabled, "disabled policies for existing groups remain visible")
		}
	}
	require.NotContains(t, afterIDs, groupIDs[0])
	require.Subset(t, afterIDs, groupIDs[1:])

	_, err = applications.SavePolicy(ctx, &service.GroupApplicationPolicy{GroupID: groupIDs[0]}, nil, user.ID)
	require.ErrorIs(t, err, service.ErrGroupApplicationUnavailable)
	history, err := applications.ListApplications(ctx, service.GroupApplicationListFilter{GroupID: groupIDs[0]})
	require.NoError(t, err)
	require.EqualValues(t, 1, history.Total)
	require.Equal(t, application.ID, history.Items[0].ID)
	require.Equal(t, application.GroupName, history.Items[0].GroupName)
	userHistory, err := applications.GetUserApplication(ctx, user.ID, application.ID)
	require.NoError(t, err)
	require.Equal(t, service.GroupApplicationStatusAwaitingReply, userHistory.Status)
	mails, err := applications.ListApplicationMails(ctx, application.ID)
	require.NoError(t, err)
	require.Len(t, mails, 1)
	attachment, err := applications.GetAttachment(ctx, attachmentIDs[0])
	require.NoError(t, err)
	require.Equal(t, []byte("%PDF-1.7\npolicy fixture"), attachment.Data)
}
