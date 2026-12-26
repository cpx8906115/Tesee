package tgwatch

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// GroupInputKind classifies what the admin typed into the
// add-group box (self-service add group by name or link).
type GroupInputKind string

const (
	InputInvite   GroupInputKind = "invite"   // t.me/+hash, t.me/joinchat/hash
	InputUsername GroupInputKind = "username" // @name, t.me/name, bare name
	InputName     GroupInputKind = "name"     // free-text group title search
	InputPeerID   GroupInputKind = "peer_id"  // -100<channel> / -<chat>
)

// GroupInput is one parsed add-group request. Exactly one of
// InviteHash / Username / Name / PeerID is meaningful.
type GroupInput struct {
	Kind       GroupInputKind
	InviteHash string
	Username   string
	Name       string
	PeerID     int64
	PeerKind   string // "channel" | "chat" for InputPeerID
}

var (
	usernameRe   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{4,31}$`)
	inviteHashRe = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)
)

// ParseGroupInput parses a group name or link as typed in the
// settings page. It never guesses: an unrecognized shape is an
// error the UI shows verbatim.
func ParseGroupInput(raw string) (GroupInput, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return GroupInput{}, fmt.Errorf("请填写群名、@用户名或邀请链接")
	}
	// tg://join?invite=HASH / tg://resolve?domain=name
	if strings.HasPrefix(strings.ToLower(s), "tg://") {
		u, err := url.Parse(s)
		if err != nil {
			return GroupInput{}, fmt.Errorf("链接无法解析")
		}
		if h := u.Query().Get("invite"); h != "" && inviteHashRe.MatchString(h) {
			return GroupInput{Kind: InputInvite, InviteHash: h}, nil
		}
		if d := u.Query().Get("domain"); usernameRe.MatchString(d) {
			return GroupInput{Kind: InputUsername, Username: d}, nil
		}
		return GroupInput{}, fmt.Errorf("tg:// 链接里没有邀请码或用户名")
	}
	// http(s)://t.me/... , t.me/... , telegram.me/...
	if host, path, ok := splitTelegramLink(s); ok {
		_ = host
		seg := strings.FieldsFunc(path, func(r rune) bool { return r == '/' })
		if len(seg) == 0 {
			return GroupInput{}, fmt.Errorf("链接里没有群信息")
		}
		switch {
		case strings.HasPrefix(seg[0], "+"):
			h := strings.TrimPrefix(seg[0], "+")
			if inviteHashRe.MatchString(h) {
				return GroupInput{Kind: InputInvite, InviteHash: h}, nil
			}
			return GroupInput{}, fmt.Errorf("邀请链接格式不正确")
		case seg[0] == "joinchat" && len(seg) >= 2:
			if inviteHashRe.MatchString(seg[1]) {
				return GroupInput{Kind: InputInvite, InviteHash: seg[1]}, nil
			}
			return GroupInput{}, fmt.Errorf("邀请链接格式不正确")
		case seg[0] == "c" && len(seg) >= 2:
			// t.me/c/<channel_id>/<msg> private channel link.
			if id, err := strconv.ParseInt(seg[1], 10, 64); err == nil && id > 0 {
				return GroupInput{Kind: InputPeerID, PeerID: id, PeerKind: "channel"}, nil
			}
			return GroupInput{}, fmt.Errorf("私有频道链接格式不正确")
		case usernameRe.MatchString(seg[0]):
			return GroupInput{Kind: InputUsername, Username: seg[0]}, nil
		default:
			return GroupInput{}, fmt.Errorf("链接里没有可识别的群用户名或邀请码")
		}
	}
	if strings.HasPrefix(s, "@") {
		name := strings.TrimSpace(strings.TrimPrefix(s, "@"))
		if usernameRe.MatchString(name) {
			return GroupInput{Kind: InputUsername, Username: name}, nil
		}
		return GroupInput{}, fmt.Errorf("@用户名格式不正确（5-32 位字母/数字/下划线）")
	}
	// Bot-style peer id: -100<channel_id> or -<chat_id>.
	if id, err := strconv.ParseInt(s, 10, 64); err == nil && id < 0 {
		abs := -id
		if abs > 1000000000000 { // -100xxxxxxxxxx
			return GroupInput{Kind: InputPeerID, PeerID: abs - 1000000000000, PeerKind: "channel"}, nil
		}
		return GroupInput{Kind: InputPeerID, PeerID: abs, PeerKind: "chat"}, nil
	}
	if usernameRe.MatchString(s) {
		return GroupInput{Kind: InputUsername, Username: s}, nil
	}
	// Anything else is a group title to search in dialogs /
	// public search. Cap length so a pasted message cannot
	// become a search query.
	if len([]rune(s)) > 128 {
		return GroupInput{}, fmt.Errorf("群名太长（最多 128 字）")
	}
	return GroupInput{Kind: InputName, Name: s}, nil
}

func splitTelegramLink(s string) (host, path string, ok bool) {
	candidate := s
	if !strings.Contains(candidate, "://") {
		candidate = "https://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return "", "", false
	}
	host = strings.ToLower(u.Hostname())
	switch host {
	case "t.me", "telegram.me", "telegram.dog":
		return host, u.Path, true
	}
	return "", "", false
}

// maskPhone keeps the country prefix and last two digits for
// the status page; the full number never leaves the runner.
func maskPhone(phone string) string {
	p := strings.TrimSpace(phone)
	if len(p) <= 5 {
		return p
	}
	return p[:3] + "****" + p[len(p)-2:]
}
