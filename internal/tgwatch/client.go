package tgwatch

// gotd/td MTProto runner: one supervised client connection.
// Login (phone+code / 2FA / QR), group resolve+join and the
// updates manager all live inside client.Run; the HTTP layer
// talks to it through the op inbox so no API call ever happens
// outside the connection callback.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"

	"github.com/cpx8906115/Tesee/core/logx"
	"github.com/cpx8906115/Tesee/internal/tgbot"
)

type op struct {
	kind     string // phone|code|password|qr|logout|add|add_candidate
	phone    string
	code     string
	password string
	input    string
	id       int64
	peerKind string
	reply    chan opResult
}

type opResult struct {
	group      *GroupView
	candidates []Candidate
	message    string
	err        error
}

func (s *Service) kick() {
	select {
	case s.kickCh <- struct{}{}:
	default:
	}
}

// Run is the supervisor loop; call in a goroutine. It starts /
// stops / restarts the MTProto runner as settings change
// (api_id/api_hash saved from the settings form take effect
// without a process restart) and backs off on failures.
func (s *Service) Run(ctx context.Context) {
	s.startWorker()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		s.supervise(ctx)
		select {
		case <-ctx.Done():
			s.stopRunner()
			return
		case <-ticker.C:
		case <-s.kickCh:
		}
	}
}

func (s *Service) supervise(ctx context.Context) {
	cfg := s.loadConfig(ctx)
	if !cfg.configured() || !cfg.enabled {
		s.stopRunner()
		if !cfg.configured() {
			s.setState(StateUnconfigured, nil, "", "")
		} else {
			s.setState(StateDisabled, nil, "", "")
		}
		return
	}
	fp := cfg.fingerprint()
	s.runnerMu.Lock()
	running := s.runnerCancel != nil && s.runnerFP == fp
	if s.runnerCancel != nil && s.runnerFP != fp {
		s.runnerCancel()
		s.runnerCancel = nil
		running = false
	}
	if running {
		s.runnerMu.Unlock()
		return
	}
	// Failure backoff: 15s doubling to 5m, reset on login.
	if s.failStreak > 0 {
		wait := time.Duration(15<<min(s.failStreak-1, 5)) * time.Second
		if wait > 5*time.Minute {
			wait = 5 * time.Minute
		}
		if time.Since(s.lastStart) < wait {
			s.runnerMu.Unlock()
			return
		}
	}
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.runnerCancel = cancel
	s.runnerFP = fp
	s.runnerDone = done
	s.lastStart = time.Now()
	s.runnerMu.Unlock()
	s.setState(StateConnecting, nil, "", "")
	go func() {
		err := s.runClient(runCtx, cfg)
		close(done)
		s.runnerMu.Lock()
		if s.runnerDone == done {
			s.runnerCancel = nil
			s.runnerFP = ""
		}
		if err != nil && runCtx.Err() == nil {
			s.failStreak++
		}
		s.runnerMu.Unlock()
		if err != nil && runCtx.Err() == nil {
			s.log.Warn("tgwatch: MTProto 连接退出，退避后重连",
				"err", logx.Redact(err.Error()))
			if s.currentState() != StateLoggedIn {
				s.setState(StateError, nil, "",
					"连接 Telegram 失败："+friendlyTGError(err))
			}
		}
		s.kick()
	}()
}

func (s *Service) stopRunner() {
	s.runnerMu.Lock()
	defer s.runnerMu.Unlock()
	if s.runnerCancel != nil {
		s.runnerCancel()
		s.runnerCancel = nil
		s.runnerFP = ""
	}
}

// sendOp delivers one operation to the runner and waits for its
// reply. Login/add flows auto-enable the watcher first.
func (s *Service) sendOp(ctx context.Context, o op, timeout time.Duration) (opResult, error) {
	cfg := s.loadConfig(ctx)
	if !cfg.configured() {
		return opResult{}, ErrNotConfigured
	}
	s.ensureEnabled(ctx)
	o.reply = make(chan opResult, 1)
	sendCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case s.inbox <- o:
	case <-sendCtx.Done():
		return opResult{}, ErrRunnerBusy
	}
	select {
	case res := <-o.reply:
		return res, res.err
	case <-sendCtx.Done():
		return opResult{}, fmt.Errorf("操作超时，请看状态后重试")
	}
}

// LoginPhone starts phone login: Telegram sends a code to the
// account's other devices / SMS.
func (s *Service) LoginPhone(ctx context.Context, phone string) error {
	phone = strings.TrimSpace(phone)
	if phone == "" {
		return fmt.Errorf("请填写手机号（带国家区号，如 +86…）")
	}
	_, err := s.sendOp(ctx, op{kind: "phone", phone: phone}, 60*time.Second)
	return err
}

// LoginCode submits the login code.
func (s *Service) LoginCode(ctx context.Context, code string) error {
	code = strings.TrimSpace(code)
	if code == "" {
		return fmt.Errorf("请填写验证码")
	}
	_, err := s.sendOp(ctx, op{kind: "code", code: code}, 60*time.Second)
	return err
}

// LoginPassword submits the 2FA password when asked.
func (s *Service) LoginPassword(ctx context.Context, password string) error {
	if password == "" {
		return fmt.Errorf("请填写两步验证密码")
	}
	_, err := s.sendOp(ctx, op{kind: "password", password: password}, 60*time.Second)
	return err
}

// LoginQR starts QR login; the token URL lands in Status.QRURL
// and rotates until scanned or superseded.
func (s *Service) LoginQR(ctx context.Context) error {
	_, err := s.sendOp(ctx, op{kind: "qr"}, 60*time.Second)
	return err
}

// Logout logs the account out and clears the stored session.
// Watched groups are kept for the next login.
func (s *Service) Logout(ctx context.Context) error {
	cfg := s.loadConfig(ctx)
	if !cfg.configured() {
		_ = s.kv.Delete(ctx, KeySession)
		s.setState(StateUnconfigured, nil, "", "")
		return nil
	}
	_, err := s.sendOp(ctx, op{kind: "logout"}, 60*time.Second)
	if err != nil {
		// Runner unreachable: still drop the local session so
		// the account is not silently kept logged in here.
		_ = s.kv.Delete(ctx, KeySession)
		s.stopRunner()
		s.setState(StateLoggedOut, nil, "", "")
		s.kick()
		return nil
	}
	return nil
}

// AddGroup resolves + joins + watches one group from a name,
// @username or invite link. Name searches with several hits
// return candidates for the admin to pick.
func (s *Service) AddGroup(ctx context.Context, input string) (*GroupView, []Candidate, error) {
	if _, err := ParseGroupInput(input); err != nil {
		return nil, nil, err
	}
	res, err := s.sendOp(ctx, op{kind: "add", input: input}, 90*time.Second)
	if err != nil {
		return nil, nil, err
	}
	return res.group, res.candidates, nil
}

// AddCandidate watches one candidate from a previous search.
func (s *Service) AddCandidate(ctx context.Context, kind string, id int64) (*GroupView, error) {
	res, err := s.sendOp(ctx, op{kind: "add_candidate", peerKind: kind, id: id},
		90*time.Second)
	if err != nil {
		return nil, err
	}
	return res.group, nil
}

// --- session storage -----------------------------------------------------

// sessionStorage persists the MTProto session in the encrypted
// settings KV (base64 inside the secret value).
type sessionStorage struct {
	s *Service
}

func (st sessionStorage) LoadSession(ctx context.Context) ([]byte, error) {
	raw, err := st.s.kv.Get(ctx, KeySession, "")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(raw) == "" {
		return nil, session.ErrNotFound
	}
	data, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return nil, session.ErrNotFound
	}
	return data, nil
}

func (st sessionStorage) StoreSession(ctx context.Context, data []byte) error {
	return st.s.kv.SetSecret(ctx, KeySession,
		base64.StdEncoding.EncodeToString(data))
}

// --- runner --------------------------------------------------------------

type qrOutcome struct {
	auth *tg.AuthAuthorization
	err  error
}

type runner struct {
	s          *Service
	cfg        config
	client     *telegram.Client
	api        *tg.Client
	gaps       *updates.Manager
	loggedIn   qrlogin.LoggedIn
	authorized bool
	user       *tg.User

	phone           string
	codeHash        string
	waitingPassword bool
	qrCancel        context.CancelFunc
	qrPasswordCh    chan string
	qrDone          chan qrOutcome
	gapsCancel      context.CancelFunc
	gapsErr         chan error
}

func (s *Service) runClient(ctx context.Context, cfg config) error {
	dispatcher := tg.NewUpdateDispatcher()
	r := &runner{
		s: s, cfg: cfg, loggedIn: qrlogin.OnLoginToken(dispatcher),
		qrDone: make(chan qrOutcome, 1), gapsErr: make(chan error, 1),
	}
	dispatcher.OnNewMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewMessage) error {
		r.onMessage(u.Message)
		return nil
	})
	dispatcher.OnNewChannelMessage(func(ctx context.Context, e tg.Entities, u *tg.UpdateNewChannelMessage) error {
		r.onMessage(u.Message)
		return nil
	})
	r.gaps = updates.New(updates.Config{Handler: dispatcher})
	r.client = telegram.NewClient(cfg.apiID, cfg.apiHash, telegram.Options{
		SessionStorage: sessionStorage{s: s},
		UpdateHandler:  r.gaps,
		Device: telegram.DeviceConfig{
			DeviceModel:    "Tesea",
			SystemVersion:  "Linux",
			AppVersion:     "1.0",
			SystemLangCode: "zh",
			LangCode:       "zh",
		},
	})
	r.api = r.client.API()
	return r.client.Run(ctx, func(ctx context.Context) error {
		return r.serve(ctx)
	})
}

func (r *runner) serve(ctx context.Context) error {
	status, err := r.client.Auth().Status(ctx)
	if err != nil {
		return err
	}
	if status.Authorized && status.User != nil {
		r.onLoggedIn(ctx, status.User)
	} else {
		r.s.setState(StateLoggedOut, nil, "", "")
	}
	for {
		select {
		case <-ctx.Done():
			if r.gapsCancel != nil {
				r.gapsCancel()
			}
			if r.qrCancel != nil {
				r.qrCancel()
			}
			return nil
		case o := <-r.s.inbox:
			r.handleOp(ctx, o)
		case out := <-r.qrDone:
			r.qrCancel = nil
			if out.err != nil {
				if ctx.Err() == nil {
					r.s.setState(StateLoggedOut, nil, "",
						"扫码登录失败："+friendlyTGError(out.err))
				}
				continue
			}
			if out.auth != nil {
				if u, ok := out.auth.User.(*tg.User); ok {
					r.onLoggedIn(ctx, u)
					continue
				}
			}
			// Authorization without a user object: re-check.
			if st, err := r.client.Auth().Status(ctx); err == nil && st.Authorized {
				r.onLoggedIn(ctx, st.User)
			}
		case err := <-r.gapsErr:
			if err != nil && ctx.Err() == nil {
				return fmt.Errorf("updates: %w", err)
			}
		}
	}
}

func (r *runner) onLoggedIn(ctx context.Context, user *tg.User) {
	if user == nil {
		return
	}
	r.authorized = true
	r.user = user
	r.phone, r.codeHash = "", ""
	r.waitingPassword = false
	r.s.runnerMu.Lock()
	r.s.failStreak = 0
	r.s.runnerMu.Unlock()
	account := &Account{
		ID: user.ID, Username: user.Username,
		Name:  strings.TrimSpace(user.FirstName + " " + user.LastName),
		Phone: maskPhone(user.Phone),
	}
	if account.Name == "" {
		account.Name = user.Username
	}
	r.s.setState(StateLoggedIn, account, "", "")
	r.s.log.Info("tgwatch: TG 账号已登录，监听中", "user_id", user.ID)
	if r.gapsCancel != nil {
		r.gapsCancel()
	}
	gapsCtx, cancel := context.WithCancel(ctx)
	r.gapsCancel = cancel
	go func() {
		err := r.gaps.Run(gapsCtx, r.api, user.ID, updates.AuthOptions{})
		if gapsCtx.Err() == nil {
			r.gapsErr <- err
		}
	}()
}

func (r *runner) handleOp(ctx context.Context, o op) {
	reply := func(res opResult) { o.reply <- res }
	switch o.kind {
	case "phone":
		if r.authorized {
			reply(opResult{err: fmt.Errorf("已登录，无需重复登录")})
			return
		}
		r.cancelQR()
		sent, err := r.client.Auth().SendCode(ctx, o.phone, auth.SendCodeOptions{})
		if err != nil {
			reply(opResult{err: fmt.Errorf("发送验证码失败：%s", friendlyTGError(err))})
			return
		}
		switch sc := sent.(type) {
		case *tg.AuthSentCode:
			r.phone, r.codeHash = o.phone, sc.PhoneCodeHash
			r.s.setState(StateWaitingCode, nil, "", "")
			reply(opResult{message: "验证码已发送"})
		case *tg.AuthSentCodeSuccess:
			if st, err := r.client.Auth().Status(ctx); err == nil && st.Authorized {
				r.onLoggedIn(ctx, st.User)
			}
			reply(opResult{message: "已登录"})
		default:
			reply(opResult{err: fmt.Errorf("发送验证码返回了非预期响应")})
		}
	case "code":
		if r.phone == "" || r.codeHash == "" {
			reply(opResult{err: fmt.Errorf("请先填写手机号获取验证码")})
			return
		}
		authorization, err := r.client.Auth().SignIn(ctx, r.phone, o.code, r.codeHash)
		if errors.Is(err, auth.ErrPasswordAuthNeeded) {
			r.waitingPassword = true
			r.s.setState(StateWaitingPassword, nil, "", "")
			reply(opResult{message: "需要两步验证密码"})
			return
		}
		if err != nil {
			reply(opResult{err: fmt.Errorf("登录失败：%s", friendlyTGError(err))})
			return
		}
		if u, ok := authorization.User.(*tg.User); ok {
			r.onLoggedIn(ctx, u)
		}
		reply(opResult{message: "登录成功"})
	case "password":
		if r.qrPasswordCh != nil {
			select {
			case r.qrPasswordCh <- o.password:
				reply(opResult{message: "已提交，等待确认"})
			default:
				reply(opResult{err: fmt.Errorf("当前不需要密码")})
			}
			return
		}
		if !r.waitingPassword {
			reply(opResult{err: fmt.Errorf("当前不需要两步验证密码")})
			return
		}
		authorization, err := r.client.Auth().Password(ctx, o.password)
		if err != nil {
			reply(opResult{err: fmt.Errorf("两步验证失败：%s", friendlyTGError(err))})
			return
		}
		if u, ok := authorization.User.(*tg.User); ok {
			r.onLoggedIn(ctx, u)
		}
		reply(opResult{message: "登录成功"})
	case "qr":
		if r.authorized {
			reply(opResult{err: fmt.Errorf("已登录，无需扫码")})
			return
		}
		r.startQR(ctx)
		reply(opResult{message: "请用 Telegram 手机端扫码"})
	case "logout":
		r.cancelQR()
		if r.gapsCancel != nil {
			r.gapsCancel()
			r.gapsCancel = nil
		}
		if r.authorized {
			_, _ = r.client.LogOut(ctx)
		}
		r.authorized = false
		r.user = nil
		_ = r.s.kv.Delete(ctx, KeySession)
		r.s.setState(StateLoggedOut, nil, "", "")
		reply(opResult{message: "已退出登录"})
	case "add":
		if !r.authorized {
			reply(opResult{err: ErrNotLoggedIn})
			return
		}
		group, candidates, err := r.addGroup(ctx, o.input)
		reply(opResult{group: group, candidates: candidates, err: err})
	case "add_candidate":
		if !r.authorized {
			reply(opResult{err: ErrNotLoggedIn})
			return
		}
		group, err := r.addCandidate(ctx, o.peerKind, o.id)
		reply(opResult{group: group, err: err})
	default:
		reply(opResult{err: fmt.Errorf("未知操作")})
	}
}

func (r *runner) cancelQR() {
	if r.qrCancel != nil {
		r.qrCancel()
		r.qrCancel = nil
	}
	r.qrPasswordCh = nil
}

func (r *runner) startQR(ctx context.Context) {
	r.cancelQR()
	qrCtx, cancel := context.WithCancel(ctx)
	r.qrCancel = cancel
	passwordCh := make(chan string, 1)
	r.qrPasswordCh = passwordCh
	qr := qrlogin.NewQR(r.api, r.cfg.apiID, r.cfg.apiHash, qrlogin.Options{
		Migrate: func(ctx context.Context, dcID int) error {
			return r.client.MigrateTo(ctx, dcID)
		},
		Password: func(ctx context.Context) (string, error) {
			r.s.setState(StateWaitingPassword, nil, "", "")
			select {
			case pw := <-passwordCh:
				return pw, nil
			case <-ctx.Done():
				return "", ctx.Err()
			}
		},
	})
	r.s.setState(StateWaitingQR, nil, "", "")
	go func() {
		authorization, err := qr.Auth(qrCtx, r.loggedIn,
			func(ctx context.Context, token qrlogin.Token) error {
				r.s.setState(StateWaitingQR, nil, token.URL(), "")
				return nil
			})
		r.qrDone <- qrOutcome{auth: authorization, err: err}
	}()
}

// --- message conversion --------------------------------------------------

func (r *runner) onMessage(mc tg.MessageClass) {
	msg, ok := mc.(*tg.Message)
	if !ok || msg.Out {
		return
	}
	var peerKind string
	var peerID int64
	switch p := msg.PeerID.(type) {
	case *tg.PeerChannel:
		peerKind, peerID = "channel", p.ChannelID
	case *tg.PeerChat:
		peerKind, peerID = "chat", p.ChatID
	default:
		return // private chats are not watched
	}
	in := IncomingMessage{
		PeerID: peerID, PeerKind: peerKind, MessageID: msg.ID,
		Text: msg.Message, Date: time.Unix(int64(msg.Date), 0),
	}
	for _, e := range msg.Entities {
		if te, ok := e.(*tg.MessageEntityTextURL); ok {
			in.Entities = append(in.Entities, tgbot.MessageEntity{
				Type: "text_link", Offset: te.Offset,
				Length: te.Length, URL: te.URL,
			})
		}
	}
	if markup, ok := msg.ReplyMarkup.(*tg.ReplyInlineMarkup); ok {
		m := &tgbot.InlineKeyboardMarkup{}
		for _, row := range markup.Rows {
			var out []tgbot.InlineKeyboardButton
			for _, btn := range row.Buttons {
				if urlType, ok := btn.Type.(*tg.InlineButtonTypeURL); ok {
					out = append(out, tgbot.InlineKeyboardButton{
						Text: btn.Text, URL: urlType.URL,
					})
				}
			}
			if len(out) > 0 {
				m.InlineKeyboard = append(m.InlineKeyboard, out)
			}
		}
		if len(m.InlineKeyboard) > 0 {
			in.Markup = m
		}
	}
	// Off the updates goroutine: pipeline persists state.
	go r.s.ProcessMessage(context.Background(), in)
}

// --- group resolve / join ------------------------------------------------

func groupFromChat(chat tg.ChatClass) (Group, bool) {
	switch c := chat.(type) {
	case *tg.Channel:
		return Group{
			ID: c.ID, Kind: "channel", Title: c.Title,
			Username: c.Username, AccessHash: c.AccessHash,
			Joined: !c.Left,
		}, true
	case *tg.Chat:
		return Group{
			ID: c.ID, Kind: "chat", Title: c.Title,
			Joined: !c.Left && !c.Deactivated,
		}, true
	}
	return Group{}, false
}

func chatsFromUpdates(u tg.UpdatesClass) []tg.ChatClass {
	switch up := u.(type) {
	case *tg.Updates:
		return up.Chats
	case *tg.UpdatesCombined:
		return up.Chats
	}
	return nil
}

// joinIfNeeded joins a channel we are not in yet and returns
// the refreshed group. Basic groups cannot be joined by id.
func (r *runner) joinIfNeeded(ctx context.Context, g Group) (Group, error) {
	if g.Joined || g.Kind != "channel" {
		return g, nil
	}
	if g.AccessHash == 0 {
		return g, fmt.Errorf("不在群「%s」内且缺少加入凭据，请用邀请链接添加", g.Title)
	}
	res, err := r.api.ChannelsJoinChannel(ctx, &tg.ChannelsJoinChannelRequest{
		Channel: &tg.InputChannel{ChannelID: g.ID, AccessHash: g.AccessHash},
	})
	if err != nil {
		return g, fmt.Errorf("加入群「%s」失败：%s", g.Title, friendlyTGError(err))
	}
	if okRes, ok := res.(*tg.MessagesChatInviteJoinResultOk); ok {
		for _, chat := range chatsFromUpdates(okRes.Updates) {
			if joined, ok := groupFromChat(chat); ok && joined.ID == g.ID {
				return joined, nil
			}
		}
	}
	g.Joined = true
	return g, nil
}

func (r *runner) watchGroup(ctx context.Context, g Group) (*GroupView, error) {
	g, err := r.joinIfNeeded(ctx, g)
	if err != nil {
		return nil, err
	}
	saved, err := r.s.upsertGroup(ctx, g)
	if err != nil {
		return nil, err
	}
	view := saved.View()
	return &view, nil
}

func (r *runner) addGroup(ctx context.Context, input string) (*GroupView, []Candidate, error) {
	parsed, err := ParseGroupInput(input)
	if err != nil {
		return nil, nil, err
	}
	switch parsed.Kind {
	case InputInvite:
		return r.addByInvite(ctx, parsed.InviteHash)
	case InputUsername:
		return r.addByUsername(ctx, parsed.Username)
	case InputPeerID:
		return r.addByPeerID(ctx, parsed.PeerKind, parsed.PeerID)
	default:
		return r.addByName(ctx, parsed.Name)
	}
}

func (r *runner) addByInvite(ctx context.Context, hash string) (*GroupView, []Candidate, error) {
	invite, err := r.api.MessagesCheckChatInvite(ctx, hash)
	if err != nil {
		return nil, nil, fmt.Errorf("邀请链接无效或已过期：%s", friendlyTGError(err))
	}
	if already, ok := invite.(*tg.ChatInviteAlready); ok {
		if g, ok := groupFromChat(already.Chat); ok {
			view, err := r.watchGroup(ctx, g)
			return view, nil, err
		}
		return nil, nil, fmt.Errorf("已在该群内，但无法识别群信息")
	}
	preview, _ := invite.(*tg.ChatInvite)
	res, err := r.api.MessagesImportChatInvite(ctx, hash)
	if err != nil {
		if tgerr.Is(err, "USER_ALREADY_PARTICIPANT") {
			return nil, nil, fmt.Errorf("已在该群内，请用群名搜索添加")
		}
		return nil, nil, fmt.Errorf("通过邀请链接加入失败：%s", friendlyTGError(err))
	}
	if okRes, ok := res.(*tg.MessagesChatInviteJoinResultOk); ok {
		for _, chat := range chatsFromUpdates(okRes.Updates) {
			if g, ok := groupFromChat(chat); ok {
				view, err := r.watchGroup(ctx, g)
				return view, nil, err
			}
		}
	}
	if preview != nil && preview.RequestNeeded {
		return nil, nil, fmt.Errorf("已提交加入「%s」的申请，管理员批准后请用群名搜索添加", preview.Title)
	}
	return nil, nil, fmt.Errorf("加入请求已提交，但未返回群信息；稍后用群名搜索添加")
}

func (r *runner) addByUsername(ctx context.Context, username string) (*GroupView, []Candidate, error) {
	resolved, err := r.api.ContactsResolveUsername(ctx,
		&tg.ContactsResolveUsernameRequest{Username: username})
	if err != nil {
		return nil, nil, fmt.Errorf("找不到 @%s：%s", username, friendlyTGError(err))
	}
	for _, chat := range resolved.Chats {
		if g, ok := groupFromChat(chat); ok {
			view, err := r.watchGroup(ctx, g)
			return view, nil, err
		}
	}
	return nil, nil, fmt.Errorf("@%s 不是群/频道（可能是个人账号或机器人）", username)
}

func (r *runner) dialogChats(ctx context.Context) ([]tg.ChatClass, error) {
	res, err := r.api.MessagesGetDialogs(ctx, &tg.MessagesGetDialogsRequest{
		Limit:      100,
		OffsetPeer: &tg.InputPeerEmpty{},
	})
	if err != nil {
		return nil, err
	}
	switch d := res.(type) {
	case *tg.MessagesDialogs:
		return d.Chats, nil
	case *tg.MessagesDialogsSlice:
		return d.Chats, nil
	}
	return nil, nil
}

func (r *runner) addByPeerID(ctx context.Context, kind string, id int64) (*GroupView, []Candidate, error) {
	chats, err := r.dialogChats(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("读取会话列表失败：%s", friendlyTGError(err))
	}
	for _, chat := range chats {
		if g, ok := groupFromChat(chat); ok && g.Kind == kind && g.ID == id {
			view, err := r.watchGroup(ctx, g)
			return view, nil, err
		}
	}
	return nil, nil, fmt.Errorf("会话列表里没有这个群；未加入的群请用邀请链接或 @用户名添加")
}

func (r *runner) addByName(ctx context.Context, name string) (*GroupView, []Candidate, error) {
	found := map[string]Group{}
	members := map[string]int{}
	collect := func(chats []tg.ChatClass, fromDialogs bool) {
		for _, chat := range chats {
			g, ok := groupFromChat(chat)
			if !ok {
				continue
			}
			if !strings.Contains(strings.ToLower(g.Title), strings.ToLower(name)) &&
				!strings.EqualFold(g.Username, name) {
				continue
			}
			key := g.Kind + ":" + fmt.Sprint(g.ID)
			if cur, exists := found[key]; !exists || (g.AccessHash != 0 && cur.AccessHash == 0) {
				found[key] = g
			}
			switch c := chat.(type) {
			case *tg.Channel:
				members[key] = c.ParticipantsCount
			case *tg.Chat:
				members[key] = c.ParticipantsCount
			}
		}
	}
	if chats, err := r.dialogChats(ctx); err == nil {
		collect(chats, true)
	}
	if res, err := r.api.ContactsSearch(ctx, &tg.ContactsSearchRequest{
		Q: name, Limit: 20,
	}); err == nil {
		collect(res.Chats, false)
	}
	if len(found) == 0 {
		return nil, nil, fmt.Errorf("没找到名为「%s」的群；可改用 @用户名或邀请链接", name)
	}
	if len(found) == 1 {
		for _, g := range found {
			view, err := r.watchGroup(ctx, g)
			return view, nil, err
		}
	}
	// Several hits: cache access hashes server-side, let the
	// admin pick. Candidates never carry the hash.
	r.s.mu.Lock()
	var candidates []Candidate
	for key, g := range found {
		r.s.candidates[key] = candidateCache{
			group: g, expires: r.s.now().Add(10 * time.Minute),
		}
		candidates = append(candidates, Candidate{
			ID: g.ID, Kind: g.Kind, Title: g.Title,
			Username: g.Username, Members: members[key], Joined: g.Joined,
		})
	}
	r.s.mu.Unlock()
	return nil, candidates, nil
}

func (r *runner) addCandidate(ctx context.Context, kind string, id int64) (*GroupView, error) {
	key := kind + ":" + fmt.Sprint(id)
	r.s.mu.Lock()
	cached, ok := r.s.candidates[key]
	if ok && r.s.now().After(cached.expires) {
		ok = false
	}
	r.s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("候选已过期，请重新搜索群名")
	}
	return r.watchGroup(ctx, cached.group)
}

// friendlyTGError maps common MTProto errors to plain Chinese.
// The raw error is redacted first; api_hash never appears in
// gotd errors, but belt-and-braces for anything echoed back.
func friendlyTGError(err error) string {
	if err == nil {
		return ""
	}
	msg := logx.Redact(err.Error())
	switch {
	case tgerr.Is(err, "PHONE_CODE_INVALID"):
		return "验证码不正确"
	case tgerr.Is(err, "PHONE_CODE_EXPIRED"):
		return "验证码已过期，请重新获取"
	case tgerr.Is(err, "PHONE_NUMBER_INVALID"):
		return "手机号格式不正确（需带国家区号）"
	case tgerr.Is(err, "PASSWORD_HASH_INVALID"):
		return "两步验证密码不正确"
	case tgerr.Is(err, "API_ID_INVALID"):
		return "api_id / api_hash 不正确"
	case tgerr.Is(err, "USERNAME_NOT_OCCUPIED"), tgerr.Is(err, "USERNAME_INVALID"):
		return "用户名不存在"
	case tgerr.Is(err, "INVITE_HASH_INVALID"), tgerr.Is(err, "INVITE_HASH_EXPIRED"):
		return "邀请链接无效或已过期"
	case tgerr.Is(err, "CHANNEL_PRIVATE"):
		return "该群为私有且账号不在群内"
	case tgerr.Is(err, "FLOOD_WAIT"):
		return "操作太频繁，Telegram 限流中，请稍后再试"
	}
	if len([]rune(msg)) > 160 {
		msg = string([]rune(msg)[:160]) + "…"
	}
	return msg
}
