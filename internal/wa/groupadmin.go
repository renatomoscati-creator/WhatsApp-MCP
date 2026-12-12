package wa

import (
	"context"
	"fmt"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// groupAdmin is the part of whatsmeow the group tools use.
type groupAdmin interface {
	CreateGroup(ctx context.Context, req whatsmeow.ReqCreateGroup) (*types.GroupInfo, error)
	GetGroupInfo(ctx context.Context, jid types.JID) (*types.GroupInfo, error)
	SetGroupTopic(ctx context.Context, jid types.JID, previousID, newID, topic string) error
	SetGroupPhoto(ctx context.Context, jid types.JID, avatar []byte) (string, error)
	SetGroupName(ctx context.Context, jid types.JID, name string) error
	SetGroupAnnounce(ctx context.Context, jid types.JID, announce bool) error
	SetGroupLocked(ctx context.Context, jid types.JID, locked bool) error
	SetGroupJoinApprovalMode(ctx context.Context, jid types.JID, mode bool) error
	SetGroupMemberAddMode(ctx context.Context, jid types.JID, mode types.GroupMemberAddMode) error
	UpdateGroupParticipants(ctx context.Context, jid types.JID, changes []types.JID, action whatsmeow.ParticipantChange) ([]types.GroupParticipant, error)
	GetGroupRequestParticipants(ctx context.Context, jid types.JID) ([]types.GroupParticipantRequest, error)
	UpdateGroupRequestParticipants(ctx context.Context, jid types.JID, changes []types.JID, action whatsmeow.ParticipantRequestChange) ([]types.GroupParticipant, error)
	LeaveGroup(ctx context.Context, jid types.JID) error
	GetGroupInviteLink(ctx context.Context, jid types.JID, reset bool) (string, error)
}

// groupsReady returns the group API when the client can act now, like ready.
func (c *Client) groupsReady() (groupAdmin, error) {
	if _, err := c.ready(); err != nil {
		return nil, err
	}
	c.mu.RLock()
	g := c.admin
	c.mu.RUnlock()
	if g == nil {
		return nil, fmt.Errorf("%w: no client", ErrNotSendable)
	}
	return g, nil
}

// CreateGroup creates a group with the given name and participants.
func (c *Client) CreateGroup(ctx context.Context, req whatsmeow.ReqCreateGroup) (*types.GroupInfo, error) {
	g, err := c.groupsReady()
	if err != nil {
		return nil, err
	}
	return g.CreateGroup(ctx, req)
}

// GetGroupInfo asks WhatsApp for a group's current info and members.
func (c *Client) GetGroupInfo(ctx context.Context, jid types.JID) (*types.GroupInfo, error) {
	g, err := c.groupsReady()
	if err != nil {
		return nil, err
	}
	return g.GetGroupInfo(ctx, jid)
}

// SetGroupTopic sets a group's description; previousID is the current
// description's id ("" makes whatsmeow look it up).
func (c *Client) SetGroupTopic(ctx context.Context, jid types.JID, previousID, topic string) error {
	g, err := c.groupsReady()
	if err != nil {
		return err
	}
	return g.SetGroupTopic(ctx, jid, previousID, "", topic)
}

// SetGroupPhoto sets a group's photo from JPEG bytes.
func (c *Client) SetGroupPhoto(ctx context.Context, jid types.JID, jpeg []byte) error {
	g, err := c.groupsReady()
	if err != nil {
		return err
	}
	_, err = g.SetGroupPhoto(ctx, jid, jpeg)
	return err
}

// SetGroupName renames a group.
func (c *Client) SetGroupName(ctx context.Context, jid types.JID, name string) error {
	g, err := c.groupsReady()
	if err != nil {
		return err
	}
	return g.SetGroupName(ctx, jid, name)
}

// SetGroupAnnounce sets whether only admins send messages.
func (c *Client) SetGroupAnnounce(ctx context.Context, jid types.JID, announce bool) error {
	g, err := c.groupsReady()
	if err != nil {
		return err
	}
	return g.SetGroupAnnounce(ctx, jid, announce)
}

// SetGroupLocked sets whether only admins edit the group's info.
func (c *Client) SetGroupLocked(ctx context.Context, jid types.JID, locked bool) error {
	g, err := c.groupsReady()
	if err != nil {
		return err
	}
	return g.SetGroupLocked(ctx, jid, locked)
}

// SetGroupJoinApprovalMode sets whether admins approve who joins by link.
func (c *Client) SetGroupJoinApprovalMode(ctx context.Context, jid types.JID, on bool) error {
	g, err := c.groupsReady()
	if err != nil {
		return err
	}
	return g.SetGroupJoinApprovalMode(ctx, jid, on)
}

// SetGroupMemberAddMode sets who may add members.
func (c *Client) SetGroupMemberAddMode(ctx context.Context, jid types.JID, mode types.GroupMemberAddMode) error {
	g, err := c.groupsReady()
	if err != nil {
		return err
	}
	return g.SetGroupMemberAddMode(ctx, jid, mode)
}

// UpdateGroupParticipants adds, removes, promotes or demotes members; the
// answer holds an error code per person WhatsApp did not change.
func (c *Client) UpdateGroupParticipants(ctx context.Context, jid types.JID, changes []types.JID, action whatsmeow.ParticipantChange) ([]types.GroupParticipant, error) {
	g, err := c.groupsReady()
	if err != nil {
		return nil, err
	}
	return g.UpdateGroupParticipants(ctx, jid, changes, action)
}

// GetGroupRequestParticipants lists the pending requests to join a group.
func (c *Client) GetGroupRequestParticipants(ctx context.Context, jid types.JID) ([]types.GroupParticipantRequest, error) {
	g, err := c.groupsReady()
	if err != nil {
		return nil, err
	}
	return g.GetGroupRequestParticipants(ctx, jid)
}

// UpdateGroupRequestParticipants approves or rejects requests to join.
func (c *Client) UpdateGroupRequestParticipants(ctx context.Context, jid types.JID, changes []types.JID, action whatsmeow.ParticipantRequestChange) ([]types.GroupParticipant, error) {
	g, err := c.groupsReady()
	if err != nil {
		return nil, err
	}
	return g.UpdateGroupRequestParticipants(ctx, jid, changes, action)
}

// LeaveGroup leaves a group.
func (c *Client) LeaveGroup(ctx context.Context, jid types.JID) error {
	g, err := c.groupsReady()
	if err != nil {
		return err
	}
	return g.LeaveGroup(ctx, jid)
}

// GetGroupInviteLink returns a group's invite link; reset revokes the old
// one and returns a new one.
func (c *Client) GetGroupInviteLink(ctx context.Context, jid types.JID, reset bool) (string, error) {
	g, err := c.groupsReady()
	if err != nil {
		return "", err
	}
	return g.GetGroupInviteLink(ctx, jid, reset)
}
