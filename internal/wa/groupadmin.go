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
