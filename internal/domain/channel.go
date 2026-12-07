package domain

// ChannelType identifies a messaging platform. It is the {channel} segment of
// POST /webhooks/{channel} and the channel_type column of employee_identities.
type ChannelType string

const (
	ChannelLINE  ChannelType = "line"
	ChannelSlack ChannelType = "slack"
	ChannelTeams ChannelType = "teams"
	ChannelMock  ChannelType = "mock"
)

func (c ChannelType) String() string { return string(c) }
