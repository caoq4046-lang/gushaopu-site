// 聊天服务端:单文件、纯 Go 标准库(含手写 RFC 6455 WebSocket)。
//
// 功能:邮箱验证码注册、用户名/邮箱登录、昵称、私聊/群聊/频道、
// 官方群聊(不可退出)、WS 实时消息与在线状态、未读数、管理后台。
// 存储:同目录 data.json(原子写 tmp+rename),密码随机 salt+SHA-256。
// 静态托管:web/index.html(优先同目录 web/,其次 ../web/),/admin 同理。
// 监听:0.0.0.0:$PORT(缺省 26100)。无任何预设账号。
//
// 环境变量:
//
//	PORT                监听端口(缺省 26100)
//	DATA_FILE           数据文件路径(缺省 ./data.json)
//	WEB_DIR             前端目录(缺省自动探测 web/ 与 ../web/)
//	SMTP_USER/SMTP_PASS Gmail 发件凭据(smtp.gmail.com:587 STARTTLS)
//	SMTP_DEBUG=1        不发信,验证码打到日志(本地测试)
//	ADMIN_PASSWORD_HASH 管理员密码 SHA-256(十六进制小写),缺省用内置哈希
package main

import (
	"bufio"
	"compress/gzip"
	"crypto/ecdsa"
	"crypto/elliptic"
	cryptorand "crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"mime"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// 常量
// ---------------------------------------------------------------------------

const (
	officialGroupID   = "official"
	officialGroupName = "官方群聊"
	systemSenderName  = "官方公告"

	codeTTL          = 10 * time.Minute // 验证码有效期
	codeResendGap    = 60 * time.Second // 同邮箱发码间隔
	adminTokenTTL    = 2 * time.Hour
	adminMaxFails    = 5
	adminLockFor     = 15 * time.Minute
	maxTextRunes     = 2000
	maxBodyBytes     = 128 << 10
	defaultMsgLim    = 50
	maxMsgLimit      = 200
	generalLimit     = 120 // 次/分钟/IP
	strictLimit      = 10  // 次/分钟/IP(登录/注册)
	codeIPLimit      = 5   // 次/分钟/IP(发码)
	smtpHost         = "smtp.gmail.com"
	smtpAddr         = "smtp.gmail.com:587"
	defaultAdminHash = "02d285e211b4aba3522bc413fda4a558427c5d0fad2c63de86303bfb06bb40a6"
)

var usernameRe = regexp.MustCompile(`^[A-Za-z0-9_]{3,20}$`)

// ---------------------------------------------------------------------------
// 数据模型(落盘 data.json)
// ---------------------------------------------------------------------------

type User struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	Nickname  string `json:"nickname"`
	Avatar    string `json:"avatar,omitempty"`
	Email     string `json:"email"`
	Salt      string `json:"salt"`
	PassHash  string `json:"pass_hash"`
	Banned    bool   `json:"banned"`
	CreatedAt int64  `json:"created_at"`
}

type Group struct {
	ID        string  `json:"id"`
	Name      string  `json:"name"`
	OwnerID   int64   `json:"owner_id"` // 0=系统(官方群)
	Members   []int64 `json:"members"`
	CreatedAt int64   `json:"created_at"`
}

type Channel struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Desc        string  `json:"desc"`
	OwnerID     int64   `json:"owner_id"`
	Subscribers []int64 `json:"subscribers"`
	CreatedAt   int64   `json:"created_at"`
}

type Message struct {
	ID         int64  `json:"id"`
	ChatID     string `json:"chat_id"`
	SenderID   int64  `json:"sender_id"` // 0=系统公告
	SenderName string `json:"sender_name"`
	Text       string `json:"text"`
	Type       string `json:"type,omitempty"` // text(默认)/image/video/file
	URL        string `json:"url,omitempty"`
	FileName   string `json:"file_name,omitempty"`
	FileSize   int64  `json:"file_size,omitempty"`
	At         int64  `json:"at"` // unix 毫秒
}

type Store struct {
	Users        map[int64]*User     `json:"users"`
	Groups       map[string]*Group   `json:"groups"`
	Channels     map[string]*Channel `json:"channels"`
	Messages     []*Message          `json:"messages"`
	Tokens       map[string]int64    `json:"tokens"`   // token -> userID
	ReadPos      map[string]int64    `json:"read_pos"` // "userID|chatID" -> last_read_at(毫秒)
	DMs          map[string]bool     `json:"dms"`      // 已发起的私聊 chat_id
	NextUserID   int64               `json:"next_user_id"`
	NextMsgID    int64               `json:"next_msg_id"`
	NextGroupSeq int64               `json:"next_group_seq"`
	NextChanSeq  int64               `json:"next_chan_seq"`
}

func newStore() *Store {
	return &Store{
		Users:        make(map[int64]*User),
		Groups:       make(map[string]*Group),
		Channels:     make(map[string]*Channel),
		Tokens:       make(map[string]int64),
		ReadPos:      make(map[string]int64),
		DMs:          make(map[string]bool),
		NextUserID:   1,
		NextMsgID:    1,
		NextGroupSeq: 1,
		NextChanSeq:  1,
	}
}

// ---------------------------------------------------------------------------
// 服务端状态
// ---------------------------------------------------------------------------

type codeEntry struct {
	code     string
	expires  time.Time
	lastSent time.Time
}

type adminFail struct {
	count     int
	lockedTil time.Time
}

type Server struct {
	mu       sync.Mutex
	store    *Store
	dataPath string

	codesMu sync.Mutex
	codes   map[string]*codeEntry // email(小写) -> 验证码

	adminMu     sync.Mutex
	adminTokens map[string]time.Time // token -> 过期时刻
	adminFails  map[string]*adminFail

	limiter *rateLimiter
	hub     *hub
}

func newServer(dataPath string) *Server {
	s := &Server{
		dataPath:    dataPath,
		codes:       make(map[string]*codeEntry),
		adminTokens: make(map[string]time.Time),
		adminFails:  make(map[string]*adminFail),
		limiter:     newRateLimiter(),
		hub:         newHub(),
	}
	s.store = s.load()
	s.mu.Lock()
	s.ensureOfficialLocked()
	s.saveLocked()
	s.mu.Unlock()
	return s
}

func (s *Server) load() *Store {
	data, err := os.ReadFile(s.dataPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("读取数据文件失败(%v),以空库启动", err)
		}
		return newStore()
	}
	st := newStore()
	if err := json.Unmarshal(data, st); err != nil {
		bak := s.dataPath + ".corrupt"
		log.Printf("数据文件损坏(%v),备份为 %s 后以空库启动", err, bak)
		_ = os.Rename(s.dataPath, bak)
		return newStore()
	}
	// 补齐可能为 nil 的 map(旧文件兼容)
	if st.Users == nil {
		st.Users = make(map[int64]*User)
	}
	if st.Groups == nil {
		st.Groups = make(map[string]*Group)
	}
	if st.Channels == nil {
		st.Channels = make(map[string]*Channel)
	}
	if st.Tokens == nil {
		st.Tokens = make(map[string]int64)
	}
	if st.ReadPos == nil {
		st.ReadPos = make(map[string]int64)
	}
	if st.DMs == nil {
		st.DMs = make(map[string]bool)
	}
	if st.NextUserID < 1 {
		st.NextUserID = 1
	}
	if st.NextMsgID < 1 {
		st.NextMsgID = 1
	}
	if st.NextGroupSeq < 1 {
		st.NextGroupSeq = 1
	}
	if st.NextChanSeq < 1 {
		st.NextChanSeq = 1
	}
	return st
}

// saveLocked 原子落盘:写 tmp 后 rename。须持有 s.mu。
func (s *Server) saveLocked() {
	data, err := json.Marshal(s.store)
	if err != nil {
		log.Printf("序列化数据失败: %v", err)
		return
	}
	tmp := s.dataPath + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		log.Printf("写数据文件失败: %v", err)
		return
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		log.Printf("写数据文件失败: %v", err)
		return
	}
	if err := f.Sync(); err != nil {
		log.Printf("同步数据文件失败: %v", err)
	}
	f.Close()
	if err := os.Rename(tmp, s.dataPath); err != nil {
		log.Printf("落盘 rename 失败: %v", err)
	}
}

// ensureOfficialLocked 确保官方群存在且全体用户都在群内。须持有 s.mu。
func (s *Server) ensureOfficialLocked() {
	g, ok := s.store.Groups[officialGroupID]
	if !ok {
		g = &Group{ID: officialGroupID, Name: officialGroupName, OwnerID: 0, CreatedAt: nowMs()}
		s.store.Groups[officialGroupID] = g
	}
	g.Name = officialGroupName
	for id := range s.store.Users {
		if !containsID(g.Members, id) {
			g.Members = append(g.Members, id)
		}
	}
}

// ---------------------------------------------------------------------------
// 小工具
// ---------------------------------------------------------------------------

func nowMs() int64 { return time.Now().UnixMilli() }

func containsID(list []int64, id int64) bool {
	for _, v := range list {
		if v == id {
			return true
		}
	}
	return false
}

func removeID(list []int64, id int64) []int64 {
	out := list[:0]
	for _, v := range list {
		if v != id {
			out = append(out, v)
		}
	}
	return out
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := cryptorand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func hashPassword(salt, password string) string {
	sum := sha256.Sum256([]byte(salt + password))
	return hex.EncodeToString(sum[:])
}

func checkPassword(u *User, password string) bool {
	got := hashPassword(u.Salt, password)
	return subtle.ConstantTimeCompare([]byte(got), []byte(u.PassHash)) == 1
}

func validEmail(email string) bool {
	if len(email) < 5 || len(email) > 254 {
		return false
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email {
		return false
	}
	at := strings.LastIndex(email, "@")
	if at < 1 {
		return false
	}
	return strings.Contains(email[at+1:], ".")
}

func dmChatID(a, b int64) string {
	if a > b {
		a, b = b, a
	}
	return fmt.Sprintf("dm:%d:%d", a, b)
}

// parseDM 解析 "dm:<min>:<max>",返回两个用户 id。
func parseDM(chatID string) (int64, int64, bool) {
	if !strings.HasPrefix(chatID, "dm:") {
		return 0, 0, false
	}
	parts := strings.Split(chatID, ":")
	if len(parts) != 3 {
		return 0, 0, false
	}
	a, err1 := strconv.ParseInt(parts[1], 10, 64)
	b, err2 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil || a <= 0 || b <= 0 || a == b {
		return 0, 0, false
	}
	return a, b, true
}

// normalizeChatID 把 dm 的两个 id 归一为 min:max,其余原样返回。
func normalizeChatID(chatID string) string {
	if a, b, ok := parseDM(chatID); ok {
		return dmChatID(a, b)
	}
	return chatID
}

func readKey(userID int64, chatID string) string {
	return fmt.Sprintf("%d|%s", userID, chatID)
}

// flexInt 兼容 JSON 数字与数字字符串。
func flexInt(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, true
	}
	var str string
	if err := json.Unmarshal(raw, &str); err == nil {
		v, err := strconv.ParseInt(strings.TrimSpace(str), 10, 64)
		if err == nil {
			return v, true
		}
	}
	return 0, false
}

// ---------------------------------------------------------------------------
// 限流:固定窗口(每分钟)
// ---------------------------------------------------------------------------

type rateLimiter struct {
	mu     sync.Mutex
	window map[string]*windowCount
}

type windowCount struct {
	minute int64
	count  int
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{window: make(map[string]*windowCount)}
}

func (rl *rateLimiter) allow(key string, limit int) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	minute := time.Now().Unix() / 60
	w, ok := rl.window[key]
	if !ok || w.minute != minute {
		// 顺手清理过期条目,避免 map 无限涨
		if len(rl.window) > 4096 {
			for k, v := range rl.window {
				if v.minute != minute {
					delete(rl.window, k)
				}
			}
		}
		rl.window[key] = &windowCount{minute: minute, count: 1}
		return true
	}
	if w.count >= limit {
		return false
	}
	w.count++
	return true
}

func clientIP(r *http.Request) string {
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if i := strings.Index(xff, ","); i > 0 {
			return strings.TrimSpace(xff[:i])
		}
		return strings.TrimSpace(xff)
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

// ---------------------------------------------------------------------------
// HTTP 基础:JSON 响应 / 请求体 / 鉴权
// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	data, err := json.Marshal(v)
	if err != nil {
		http.Error(w, `{"ok":false,"error":"internal"}`, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(v); err != nil {
		writeErr(w, http.StatusBadRequest, "请求格式不正确")
		return false
	}
	return true
}

// requireUser 解析 Authorization: Bearer <token>,返回当前用户。
func (s *Server) requireUser(w http.ResponseWriter, r *http.Request) (*User, bool) {
	token := ""
	if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
		token = strings.TrimSpace(h[len("Bearer "):])
	}
	u, ok := s.userByToken(token)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "未登录或登录已失效")
		return nil, false
	}
	if u.Banned {
		writeErr(w, http.StatusForbidden, "账号已被封禁")
		return nil, false
	}
	return u, true
}

func (s *Server) userByToken(token string) (*User, bool) {
	if token == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	uid, ok := s.store.Tokens[token]
	if !ok {
		return nil, false
	}
	u, ok := s.store.Users[uid]
	return u, ok
}

func userView(u *User) map[string]any {
	return map[string]any{
		"id": u.ID, "username": u.Username, "nickname": u.Nickname, "email": u.Email, "avatar": u.Avatar,
	}
}

func publicUserView(u *User) map[string]any {
	return map[string]any{"id": u.ID, "username": u.Username, "nickname": u.Nickname, "avatar": u.Avatar}
}

// issueTokenLocked 发 token 并落盘。须持有 s.mu。
func (s *Server) issueTokenLocked(userID int64) string {
	token := randHex(32)
	s.store.Tokens[token] = userID
	s.saveLocked()
	return token
}

// ---------------------------------------------------------------------------
// 路由与中间件
// ---------------------------------------------------------------------------

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /api/register/code", s.handleRegisterCode)
	mux.HandleFunc("POST /api/register", s.handleRegister)
	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("GET /api/me", s.handleMe)
	mux.HandleFunc("POST /api/me/nickname", s.handleNickname)
	mux.HandleFunc("GET /api/users/search", s.handleSearchUsers)
	mux.HandleFunc("GET /api/chats", s.handleChats)
	mux.HandleFunc("POST /api/chats/read", s.handleMarkRead)
	mux.HandleFunc("POST /api/dm", s.handleDM)
	mux.HandleFunc("GET /api/messages", s.handleGetMessages)
	mux.HandleFunc("POST /api/messages", s.handlePostMessage)
	mux.HandleFunc("POST /api/upload", s.handleUpload)
	mux.HandleFunc("POST /api/me/avatar", s.handleAvatar)
	mux.HandleFunc("GET /files/{name}", s.handleFile)
	mux.HandleFunc("POST /api/groups", s.handleCreateGroup)
	mux.HandleFunc("GET /api/groups/{id}", s.handleGetGroup)
	mux.HandleFunc("POST /api/groups/{id}/members", s.handleAddMember)
	mux.HandleFunc("POST /api/groups/{id}/leave", s.handleLeaveGroup)
	mux.HandleFunc("POST /api/channels", s.handleCreateChannel)
	mux.HandleFunc("GET /api/channels", s.handleListChannels)
	mux.HandleFunc("POST /api/channels/{id}/subscribe", s.handleSubscribe)
	mux.HandleFunc("POST /api/channels/{id}/unsubscribe", s.handleUnsubscribe)
	mux.HandleFunc("POST /api/admin/login", s.handleAdminLogin)
	mux.HandleFunc("GET /api/admin/overview", s.handleAdminOverview)
	mux.HandleFunc("GET /api/admin/users", s.handleAdminUsers)
	mux.HandleFunc("POST /api/admin/users/{id}/ban", s.handleAdminBan)
	mux.HandleFunc("DELETE /api/admin/users/{id}", s.handleAdminDeleteUser)
	mux.HandleFunc("GET /api/admin/groups", s.handleAdminGroups)
	mux.HandleFunc("DELETE /api/admin/groups/{id}", s.handleAdminDeleteGroup)
	mux.HandleFunc("GET /api/admin/channels", s.handleAdminChannels)
	mux.HandleFunc("DELETE /api/admin/channels/{id}", s.handleAdminDeleteChannel)
	mux.HandleFunc("POST /api/admin/announce", s.handleAdminAnnounce)
	mux.HandleFunc("GET /ws", s.handleWS)
	mux.HandleFunc("GET /", s.handleStatic)
	return s.middleware(mux)
}

func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// CORS:网页版同源;APK 内 WebView 从 assets 加载页面需跨源访问 API。
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Admin-Token")
		w.Header().Set("Access-Control-Max-Age", "86400")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		// 普通限流(静态页与健康检查不限)
		if strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/ws" {
			if !s.limiter.allow("ip:"+clientIP(r), generalLimit) {
				writeErr(w, http.StatusTooManyRequests, "请求太频繁,请稍后再试")
				return
			}
		}
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("panic: %v (%s %s)", rec, r.Method, r.URL.Path)
				writeErr(w, http.StatusInternalServerError, "服务器内部错误")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// strictLimitCheck 登录/注册等敏感接口的更严限流。
func (s *Server) strictLimitCheck(w http.ResponseWriter, r *http.Request, bucket string, limit int) bool {
	if !s.limiter.allow(bucket+":"+clientIP(r), limit) {
		writeErr(w, http.StatusTooManyRequests, "操作太频繁,请稍后再试")
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// 注册 / 登录
// ---------------------------------------------------------------------------

func (s *Server) handleRegisterCode(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email string `json:"email"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if !validEmail(email) {
		writeErr(w, http.StatusBadRequest, "邮箱格式不正确")
		return
	}
	if !s.strictLimitCheck(w, r, "code", codeIPLimit) {
		return
	}
	s.codesMu.Lock()
	if e, ok := s.codes[email]; ok && time.Since(e.lastSent) < codeResendGap {
		s.codesMu.Unlock()
		writeErr(w, http.StatusTooManyRequests, "验证码发送太频繁,请 60 秒后再试")
		return
	}
	s.codesMu.Unlock()

	code := fmt.Sprintf("%06d", randBelow(1000000))
	if err := sendMailCode(email, code); err != nil {
		log.Printf("发送验证码失败(%s): %v", email, err)
		writeErr(w, http.StatusBadGateway, "验证码发送失败,请稍后再试")
		return
	}
	s.codesMu.Lock()
	s.codes[email] = &codeEntry{code: code, expires: time.Now().Add(codeTTL), lastSent: time.Now()}
	s.codesMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func randBelow(n int) int {
	var b [4]byte
	if _, err := cryptorand.Read(b[:]); err != nil {
		panic(err)
	}
	return int(binary.BigEndian.Uint32(b[:]) % uint32(n))
}

// sendMailCode 经 Gmail SMTP(STARTTLS)发验证码;SMTP_DEBUG=1 时只打日志。
func sendMailCode(email, code string) error {
	if os.Getenv("SMTP_DEBUG") == "1" {
		log.Printf("SMTP_DEBUG 验证码 %s -> %s", email, code)
		return nil
	}
	user := strings.TrimSpace(os.Getenv("SMTP_USER"))
	pass := strings.ReplaceAll(os.Getenv("SMTP_PASS"), " ", "")
	if user == "" || pass == "" {
		return errors.New("SMTP 凭据未配置")
	}
	// 先试 587 STARTTLS,失败再试 465 隐式 TLS;每步错误都打日志便于定位。
	if err := sendMailVia(user, pass, email, code, false); err != nil {
		log.Printf("SMTP 587 发送失败: %v", err)
		if err2 := sendMailVia(user, pass, email, code, true); err2 != nil {
			log.Printf("SMTP 465 发送失败: %v", err2)
			return err2
		}
	}
	return nil
}

func sendMailVia(user, pass, email, code string, implicitTLS bool) error {
	addr := smtpAddr
	if implicitTLS {
		addr = smtpHost + ":465"
	}
	var conn net.Conn
	var err error
	if implicitTLS {
		d := &net.Dialer{Timeout: 10 * time.Second}
		conn, err = tls.DialWithDialer(d, "tcp", addr, &tls.Config{ServerName: smtpHost})
	} else {
		conn, err = net.DialTimeout("tcp", addr, 10*time.Second)
	}
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	c, err := smtp.NewClient(conn, smtpHost)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if !implicitTLS {
		if err := c.StartTLS(&tls.Config{ServerName: smtpHost}); err != nil {
			return err
		}
	}
	if err := c.Auth(smtp.PlainAuth("", user, pass, smtpHost)); err != nil {
		return err
	}
	if err := c.Mail(user); err != nil {
		return err
	}
	if err := c.Rcpt(email); err != nil {
		return err
	}
	wc, err := c.Data()
	if err != nil {
		return err
	}
	subject := "=?UTF-8?B?" + base64.StdEncoding.EncodeToString([]byte("注册验证码")) + "?="
	body := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n你的注册验证码是 %s,10 分钟内有效。如非本人操作请忽略。\r\n", user, email, subject, code)
	if _, err := wc.Write([]byte(body)); err != nil {
		return err
	}
	if err := wc.Close(); err != nil {
		return err
	}
	return c.Quit()
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email    string `json:"email"`
		Code     string `json:"code"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if !s.strictLimitCheck(w, r, "register", strictLimit) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	username := strings.TrimSpace(req.Username)
	if !validEmail(email) {
		writeErr(w, http.StatusBadRequest, "邮箱格式不正确")
		return
	}
	if !usernameRe.MatchString(username) {
		writeErr(w, http.StatusBadRequest, "用户名需为 3–20 位字母、数字或下划线")
		return
	}
	if utf8.RuneCountInString(req.Password) < 6 {
		writeErr(w, http.StatusBadRequest, "密码至少 6 位")
		return
	}
	// 校验验证码(成功后消费)
	s.codesMu.Lock()
	entry, ok := s.codes[email]
	codeOK := ok && time.Now().Before(entry.expires) &&
		subtle.ConstantTimeCompare([]byte(entry.code), []byte(strings.TrimSpace(req.Code))) == 1
	if codeOK {
		delete(s.codes, email)
	}
	s.codesMu.Unlock()
	if !codeOK {
		writeErr(w, http.StatusBadRequest, "验证码不正确或已过期")
		return
	}

	s.mu.Lock()
	for _, u := range s.store.Users {
		if strings.EqualFold(u.Username, username) {
			s.mu.Unlock()
			writeErr(w, http.StatusConflict, "用户名已被占用")
			return
		}
		if strings.EqualFold(u.Email, email) {
			s.mu.Unlock()
			writeErr(w, http.StatusConflict, "该邮箱已注册")
			return
		}
	}
	salt := randHex(16)
	u := &User{
		ID:        s.store.NextUserID,
		Username:  username,
		Nickname:  username,
		Email:     email,
		Salt:      salt,
		PassHash:  hashPassword(salt, req.Password),
		CreatedAt: nowMs(),
	}
	s.store.NextUserID++
	s.store.Users[u.ID] = u
	if g := s.store.Groups[officialGroupID]; g != nil && !containsID(g.Members, u.ID) {
		g.Members = append(g.Members, u.ID)
	}
	token := s.issueTokenLocked(u.ID)
	view := userView(u)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token": token, "user": view})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Account  string `json:"account"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if !s.strictLimitCheck(w, r, "login", strictLimit) {
		return
	}
	account := strings.TrimSpace(req.Account)
	s.mu.Lock()
	var found *User
	for _, u := range s.store.Users {
		if strings.EqualFold(u.Username, account) || strings.EqualFold(u.Email, account) {
			found = u
			break
		}
	}
	if found == nil || !checkPassword(found, req.Password) {
		s.mu.Unlock()
		writeErr(w, http.StatusUnauthorized, "账号或密码不正确")
		return
	}
	if found.Banned {
		s.mu.Unlock()
		writeErr(w, http.StatusForbidden, "账号已被封禁")
		return
	}
	token := s.issueTokenLocked(found.ID)
	view := userView(found)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token": token, "user": view})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	view := userView(u)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": view})
}

func (s *Server) handleNickname(w http.ResponseWriter, r *http.Request) {
	u, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		Nickname string `json:"nickname"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	nickname := strings.TrimSpace(req.Nickname)
	if nickname == "" || utf8.RuneCountInString(nickname) > 30 {
		writeErr(w, http.StatusBadRequest, "昵称需为 1–30 个字")
		return
	}
	s.mu.Lock()
	u.Nickname = nickname
	s.saveLocked()
	view := userView(u)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": view})
}

func (s *Server) handleSearchUsers(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	out := []map[string]any{}
	if q != "" {
		s.mu.Lock()
		for _, u := range s.store.Users {
			if u.ID == me.ID || u.Banned {
				continue
			}
			if strings.Contains(strings.ToLower(u.Username), q) || strings.Contains(strings.ToLower(u.Nickname), q) {
				out = append(out, publicUserView(u))
			}
		}
		s.mu.Unlock()
		sort.Slice(out, func(i, j int) bool { return out[i]["id"].(int64) < out[j]["id"].(int64) })
		if len(out) > 20 {
			out = out[:20]
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// ---------------------------------------------------------------------------
// 会话与消息
// ---------------------------------------------------------------------------

// chatKindLocked 判断会话类型并校验存在性。须持有 s.mu。
// 返回 kind: "dm"/"group"/"channel";members 为可接收广播的用户 id 列表。
func (s *Server) chatInfoLocked(chatID string) (kind string, members []int64, exists bool) {
	if a, b, ok := parseDM(chatID); ok {
		if _, okA := s.store.Users[a]; !okA {
			return "", nil, false
		}
		if _, okB := s.store.Users[b]; !okB {
			return "", nil, false
		}
		return "dm", []int64{a, b}, true
	}
	if g, ok := s.store.Groups[chatID]; ok {
		return "group", append([]int64(nil), g.Members...), true
	}
	if ch, ok := s.store.Channels[chatID]; ok {
		m := append([]int64(nil), ch.Subscribers...)
		if !containsID(m, ch.OwnerID) {
			m = append(m, ch.OwnerID)
		}
		return "channel", m, true
	}
	return "", nil, false
}

// canReadLocked 用户能否读该会话(私聊参与者/群成员/频道订阅者或频道主)。
func (s *Server) canReadLocked(userID int64, chatID string) bool {
	_, members, exists := s.chatInfoLocked(chatID)
	return exists && containsID(members, userID)
}

// canPostLocked 用户能否在该会话发言。频道只有频道主可发。
func (s *Server) canPostLocked(userID int64, chatID string) (bool, string) {
	kind, members, exists := s.chatInfoLocked(chatID)
	if !exists {
		return false, "会话不存在"
	}
	if kind == "channel" {
		if s.store.Channels[chatID].OwnerID != userID {
			return false, "频道只有频道主可以发言"
		}
		return true, ""
	}
	if !containsID(members, userID) {
		return false, "你不在该会话中"
	}
	return true, ""
}

// myChatsLocked 我参与的全部会话 id -> type。须持有 s.mu。
func (s *Server) myChatsLocked(userID int64) map[string]string {
	out := make(map[string]string)
	for chatID := range s.store.DMs {
		if a, b, ok := parseDM(chatID); ok && (a == userID || b == userID) {
			if _, members, exists := s.chatInfoLocked(chatID); exists && containsID(members, userID) {
				out[chatID] = "dm"
			}
		}
	}
	// 有消息往来但未登记的私聊(兜底)
	for _, m := range s.store.Messages {
		if a, b, ok := parseDM(m.ChatID); ok && (a == userID || b == userID) {
			out[m.ChatID] = "dm"
		}
	}
	for id, g := range s.store.Groups {
		if containsID(g.Members, userID) {
			out[id] = "group"
		}
	}
	for id, ch := range s.store.Channels {
		if containsID(ch.Subscribers, userID) || ch.OwnerID == userID {
			out[id] = "channel"
		}
	}
	return out
}

// chatTitleLocked 会话标题。须持有 s.mu。
func (s *Server) chatTitleLocked(userID int64, chatID, kind string) string {
	switch kind {
	case "dm":
		a, b, _ := parseDM(chatID)
		other := a
		if other == userID {
			other = b
		}
		if u, ok := s.store.Users[other]; ok {
			return u.Nickname
		}
		return "已注销用户"
	case "group":
		if chatID == officialGroupID {
			return officialGroupName
		}
		return s.store.Groups[chatID].Name
	case "channel":
		return s.store.Channels[chatID].Name
	}
	return chatID
}

func (s *Server) handleChats(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	mine := s.myChatsLocked(me.ID)
	type agg struct {
		lastText string
		lastAt   int64
		unread   int
	}
	stats := make(map[string]*agg)
	for id := range mine {
		stats[id] = &agg{}
	}
	for _, m := range s.store.Messages {
		st, ok := stats[m.ChatID]
		if !ok {
			continue
		}
		if m.At >= st.lastAt {
			st.lastAt = m.At
			st.lastText = m.Text
		}
		if m.SenderID != me.ID && m.At > s.store.ReadPos[readKey(me.ID, m.ChatID)] {
			st.unread++
		}
	}
	out := []map[string]any{}
	for id, kind := range mine {
		st := stats[id]
		item := map[string]any{
			"type":         kind,
			"id":           id,
			"title":        s.chatTitleLocked(me.ID, id, kind),
			"last_message": st.lastText,
			"last_at":      st.lastAt,
			"unread":       st.unread,
		}
		if kind == "dm" {
			a, b, _ := parseDM(id)
			peer := a
			if peer == me.ID {
				peer = b
			}
			item["peer_id"] = peer
			if u, ok := s.store.Users[peer]; ok {
				item["peer_username"] = u.Username
			}
		}
		out = append(out, item)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i]["last_at"].(int64) != out[j]["last_at"].(int64) {
			return out[i]["last_at"].(int64) > out[j]["last_at"].(int64)
		}
		return out[i]["id"].(string) < out[j]["id"].(string)
	})
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleMarkRead(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		ChatID string `json:"chat_id"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	chatID := normalizeChatID(strings.TrimSpace(req.ChatID))
	s.mu.Lock()
	if !s.canReadLocked(me.ID, chatID) {
		s.mu.Unlock()
		writeErr(w, http.StatusForbidden, "你不在该会话中")
		return
	}
	s.markReadLocked(me.ID, chatID)
	s.saveLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// markReadLocked 把已读位置推进到该会话最后一条消息时刻(或现在)。须持有 s.mu。
func (s *Server) markReadLocked(userID int64, chatID string) {
	pos := nowMs()
	for i := len(s.store.Messages) - 1; i >= 0; i-- {
		if s.store.Messages[i].ChatID == chatID {
			if s.store.Messages[i].At > pos {
				pos = s.store.Messages[i].At
			}
			break
		}
	}
	s.store.ReadPos[readKey(userID, chatID)] = pos
}

func (s *Server) handleDM(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		UserID json.RawMessage `json:"user_id"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	targetID, valid := flexInt(req.UserID)
	if !valid || targetID == me.ID {
		writeErr(w, http.StatusBadRequest, "user_id 不正确")
		return
	}
	s.mu.Lock()
	target, exists := s.store.Users[targetID]
	if !exists {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	chatID := dmChatID(me.ID, targetID)
	s.store.DMs[chatID] = true
	s.saveLocked()
	title := target.Nickname
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "chat_id": chatID, "type": "dm", "title": title, "peer_id": targetID})
}

// messageView 消息对外视图(sender_name 取当前昵称)。须持有 s.mu。
func (s *Server) messageViewLocked(m *Message) map[string]any {
	name := m.SenderName
	if m.SenderID > 0 {
		if u, ok := s.store.Users[m.SenderID]; ok {
			name = u.Nickname
		}
	}
	typ := m.Type
	if typ == "" {
		typ = "text"
	}
	return map[string]any{
		"id": m.ID, "chat_id": m.ChatID, "sender_id": m.SenderID,
		"sender_name": name, "text": m.Text, "at": m.At,
		"type": typ, "url": m.URL, "file_name": m.FileName, "file_size": m.FileSize,
	}
}

func (s *Server) handleGetMessages(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	chatID := normalizeChatID(strings.TrimSpace(q.Get("chat_id")))
	if chatID == "" {
		writeErr(w, http.StatusBadRequest, "缺少 chat_id")
		return
	}
	limit := defaultMsgLim
	if v := q.Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > maxMsgLimit {
		limit = maxMsgLimit
	}
	// before:消息 id 或毫秒时间戳或 RFC3339,取其之前的消息
	var beforeID, beforeAt int64
	if v := strings.TrimSpace(q.Get("before")); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			beforeAt = t.UnixMilli()
		} else if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			if n > 1_000_000_000_000 {
				beforeAt = n
			} else {
				beforeID = n
			}
		}
	}
	s.mu.Lock()
	if _, _, exists := s.chatInfoLocked(chatID); !exists {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "会话不存在")
		return
	}
	if !s.canReadLocked(me.ID, chatID) {
		s.mu.Unlock()
		writeErr(w, http.StatusForbidden, "你不在该会话中")
		return
	}
	var matched []*Message
	for _, m := range s.store.Messages {
		if m.ChatID != chatID {
			continue
		}
		if beforeID > 0 && m.ID >= beforeID {
			continue
		}
		if beforeAt > 0 && m.At >= beforeAt {
			continue
		}
		matched = append(matched, m)
	}
	if len(matched) > limit {
		matched = matched[len(matched)-limit:]
	}
	out := []map[string]any{}
	for _, m := range matched {
		out = append(out, s.messageViewLocked(m))
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// sendMessage 发消息核心(REST/WS 共用):校验、落盘、广播。
// 返回消息视图与 HTTP 状态码(成功 200)。
func (s *Server) sendMessage(sender *User, chatID, text string) (map[string]any, int, string) {
	return s.sendMessageMedia(sender, chatID, text, "", "", "", 0)
}

func (s *Server) sendMessageMedia(sender *User, chatID, text, typ, url, fileName string, fileSize int64) (map[string]any, int, string) {
	chatID = normalizeChatID(strings.TrimSpace(chatID))
	text = strings.TrimSpace(text)
	if typ != "image" && typ != "video" && typ != "file" {
		typ = "text"
	}
	if typ != "text" {
		if !strings.HasPrefix(url, "/files/") {
			return nil, http.StatusBadRequest, "文件地址无效"
		}
		if text == "" {
			text = fileName
		}
	}
	if chatID == "" || text == "" {
		return nil, http.StatusBadRequest, "chat_id 与 text 不能为空"
	}
	if utf8.RuneCountInString(text) > maxTextRunes {
		return nil, http.StatusBadRequest, "消息太长(上限 2000 字)"
	}
	s.mu.Lock()
	if ok, reason := s.canPostLocked(sender.ID, chatID); !ok {
		s.mu.Unlock()
		status := http.StatusForbidden
		if reason == "会话不存在" {
			status = http.StatusNotFound
		}
		return nil, status, reason
	}
	m := &Message{
		ID:         s.store.NextMsgID,
		ChatID:     chatID,
		SenderID:   sender.ID,
		SenderName: sender.Nickname,
		Text:       text,
		Type:       typ,
		URL:        url,
		FileName:   fileName,
		FileSize:   fileSize,
		At:         nowMs(),
	}
	s.store.NextMsgID++
	s.store.Messages = append(s.store.Messages, m)
	if a, b, isDM := parseDM(chatID); isDM {
		_ = a
		_ = b
		s.store.DMs[chatID] = true
	}
	s.store.ReadPos[readKey(sender.ID, chatID)] = m.At
	_, members, _ := s.chatInfoLocked(chatID)
	view := s.messageViewLocked(m)
	s.saveLocked()
	s.mu.Unlock()

	s.hub.broadcast(members, map[string]any{"t": "message", "message": view})
	return view, http.StatusOK, ""
}

func (s *Server) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		ChatID   string `json:"chat_id"`
		Text     string `json:"text"`
		Type     string `json:"type"`
		URL      string `json:"url"`
		FileName string `json:"file_name"`
		FileSize int64  `json:"file_size"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	view, status, errMsg := s.sendMessageMedia(me, req.ChatID, req.Text, req.Type, req.URL, req.FileName, req.FileSize)
	if status != http.StatusOK {
		writeErr(w, status, errMsg)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// ---------------------------------------------------------------------------
// 群聊
// ---------------------------------------------------------------------------

func (s *Server) groupViewLocked(g *Group) map[string]any {
	members := []map[string]any{}
	for _, id := range g.Members {
		if u, ok := s.store.Users[id]; ok {
			members = append(members, publicUserView(u))
		}
	}
	return map[string]any{
		"ok": true, "id": g.ID, "name": g.Name, "owner_id": g.OwnerID,
		"members": members, "member_ids": append([]int64(nil), g.Members...),
		"member_count": len(g.Members),
	}
}

// ---------------------------------------------------------------------------
// 文件上传 / 头像 / 文件下载
// ---------------------------------------------------------------------------

const maxUploadBytes = 25 << 20

func (s *Server) handleUpload(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireUser(w, r); !ok {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadBytes)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		writeErr(w, http.StatusBadRequest, "文件过大或格式不对(上限 25MB)")
		return
	}
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeErr(w, http.StatusBadRequest, "缺少文件")
		return
	}
	defer f.Close()
	ext := strings.ToLower(filepath.Ext(hdr.Filename))
	if len(ext) > 10 || strings.ContainsAny(ext, "/\\") {
		ext = ".bin"
	}
	name := randHex(16) + ext
	if err := os.MkdirAll("uploads", 0o755); err != nil {
		writeErr(w, http.StatusInternalServerError, "存储失败")
		return
	}
	dst, err := os.Create(filepath.Join("uploads", name))
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "存储失败")
		return
	}
	size, err := io.Copy(dst, f)
	dst.Close()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "存储失败")
		return
	}
	ct := hdr.Header.Get("Content-Type")
	if ct == "" {
		ct = mime.TypeByExtension(ext)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "url": "/files/" + name, "name": hdr.Filename, "size": size, "mime": ct,
	})
}

func (s *Server) handleFile(w http.ResponseWriter, r *http.Request) {
	name := filepath.Base(r.PathValue("name"))
	if name == "" || name != r.PathValue("name") {
		http.NotFound(w, r)
		return
	}
	p := filepath.Join("uploads", name)
	f, err := os.Open(p)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(name)))
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, name, st.ModTime(), f)
}

func (s *Server) handleAvatar(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		URL string `json:"url"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	if !strings.HasPrefix(req.URL, "/files/") {
		writeErr(w, http.StatusBadRequest, "头像地址无效")
		return
	}
	s.mu.Lock()
	me.Avatar = req.URL
	s.saveLocked()
	view := userView(me)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": view})
}

func (s *Server) handleCreateGroup(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || utf8.RuneCountInString(name) > 50 {
		writeErr(w, http.StatusBadRequest, "群名需为 1–50 个字")
		return
	}
	s.mu.Lock()
	g := &Group{
		ID:        fmt.Sprintf("g%d", s.store.NextGroupSeq),
		Name:      name,
		OwnerID:   me.ID,
		Members:   []int64{me.ID},
		CreatedAt: nowMs(),
	}
	s.store.NextGroupSeq++
	s.store.Groups[g.ID] = g
	s.saveLocked()
	view := s.groupViewLocked(g)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleGetGroup(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	g, exists := s.store.Groups[r.PathValue("id")]
	if !exists {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "群不存在")
		return
	}
	if !containsID(g.Members, me.ID) {
		s.mu.Unlock()
		writeErr(w, http.StatusForbidden, "你不在该群中")
		return
	}
	view := s.groupViewLocked(g)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleAddMember(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		UserID json.RawMessage `json:"user_id"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	targetID, valid := flexInt(req.UserID)
	if !valid {
		writeErr(w, http.StatusBadRequest, "user_id 不正确")
		return
	}
	s.mu.Lock()
	g, exists := s.store.Groups[r.PathValue("id")]
	if !exists {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "群不存在")
		return
	}
	if !containsID(g.Members, me.ID) {
		s.mu.Unlock()
		writeErr(w, http.StatusForbidden, "只有群成员可以加人")
		return
	}
	if _, exists := s.store.Users[targetID]; !exists {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	if !containsID(g.Members, targetID) {
		g.Members = append(g.Members, targetID)
		s.saveLocked()
	}
	view := s.groupViewLocked(g)
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "group": view})
}

func (s *Server) handleLeaveGroup(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if id == officialGroupID {
		writeErr(w, http.StatusForbidden, "官方群聊不可退出")
		return
	}
	s.mu.Lock()
	g, exists := s.store.Groups[id]
	if !exists {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "群不存在")
		return
	}
	if !containsID(g.Members, me.ID) {
		s.mu.Unlock()
		writeErr(w, http.StatusForbidden, "你不在该群中")
		return
	}
	g.Members = removeID(g.Members, me.ID)
	if len(g.Members) == 0 {
		s.deleteChatLocked(id)
		delete(s.store.Groups, id)
	} else if g.OwnerID == me.ID {
		g.OwnerID = g.Members[0] // 群主退群:顺位转让
	}
	s.saveLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// deleteChatLocked 删除某会话的全部消息与已读记录。须持有 s.mu。
func (s *Server) deleteChatLocked(chatID string) {
	kept := s.store.Messages[:0]
	for _, m := range s.store.Messages {
		if m.ChatID != chatID {
			kept = append(kept, m)
		}
	}
	s.store.Messages = kept
	suffix := "|" + chatID
	for k := range s.store.ReadPos {
		if strings.HasSuffix(k, suffix) {
			delete(s.store.ReadPos, k)
		}
	}
	delete(s.store.DMs, chatID)
}

// ---------------------------------------------------------------------------
// 频道
// ---------------------------------------------------------------------------

func (s *Server) channelViewLocked(ch *Channel, userID int64) map[string]any {
	return map[string]any{
		"id": ch.ID, "name": ch.Name, "desc": ch.Desc, "owner_id": ch.OwnerID,
		"subscribers": len(ch.Subscribers),
		"subscribed":  containsID(ch.Subscribers, userID) || ch.OwnerID == userID,
	}
}

func (s *Server) handleCreateChannel(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
		Desc string `json:"desc"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	name := strings.TrimSpace(req.Name)
	desc := strings.TrimSpace(req.Desc)
	if name == "" || utf8.RuneCountInString(name) > 50 {
		writeErr(w, http.StatusBadRequest, "频道名需为 1–50 个字")
		return
	}
	if utf8.RuneCountInString(desc) > 200 {
		writeErr(w, http.StatusBadRequest, "频道简介太长(上限 200 字)")
		return
	}
	s.mu.Lock()
	ch := &Channel{
		ID:          fmt.Sprintf("c%d", s.store.NextChanSeq),
		Name:        name,
		Desc:        desc,
		OwnerID:     me.ID,
		Subscribers: []int64{me.ID},
		CreatedAt:   nowMs(),
	}
	s.store.NextChanSeq++
	s.store.Channels[ch.ID] = ch
	s.saveLocked()
	view := s.channelViewLocked(ch, me.ID)
	view["ok"] = true
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleListChannels(w http.ResponseWriter, r *http.Request) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	out := []map[string]any{}
	for _, ch := range s.store.Channels {
		out = append(out, s.channelViewLocked(ch, me.ID))
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i]["id"].(string) < out[j]["id"].(string) })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSubscribe(w http.ResponseWriter, r *http.Request) {
	s.subscribe(w, r, true)
}

func (s *Server) handleUnsubscribe(w http.ResponseWriter, r *http.Request) {
	s.subscribe(w, r, false)
}

func (s *Server) subscribe(w http.ResponseWriter, r *http.Request, sub bool) {
	me, ok := s.requireUser(w, r)
	if !ok {
		return
	}
	s.mu.Lock()
	ch, exists := s.store.Channels[r.PathValue("id")]
	if !exists {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "频道不存在")
		return
	}
	if sub {
		if !containsID(ch.Subscribers, me.ID) {
			ch.Subscribers = append(ch.Subscribers, me.ID)
		}
	} else {
		ch.Subscribers = removeID(ch.Subscribers, me.ID)
	}
	s.saveLocked()
	view := s.channelViewLocked(ch, me.ID)
	view["ok"] = true
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, view)
}

// ---------------------------------------------------------------------------
// 管理后台
// ---------------------------------------------------------------------------

func adminExpectedHash() string {
	if h := strings.ToLower(strings.TrimSpace(os.Getenv("ADMIN_PASSWORD_HASH"))); h != "" {
		return h
	}
	return defaultAdminHash
}

func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	ip := clientIP(r)
	s.adminMu.Lock()
	if f, ok := s.adminFails[ip]; ok && time.Now().Before(f.lockedTil) {
		s.adminMu.Unlock()
		writeErr(w, http.StatusTooManyRequests, "登录尝试过多,请 15 分钟后再试")
		return
	}
	s.adminMu.Unlock()

	sum := sha256.Sum256([]byte(req.Password))
	got := hex.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(got), []byte(adminExpectedHash())) != 1 {
		s.adminMu.Lock()
		f := s.adminFails[ip]
		if f == nil {
			f = &adminFail{}
			s.adminFails[ip] = f
		}
		f.count++
		if f.count >= adminMaxFails {
			f.lockedTil = time.Now().Add(adminLockFor)
			f.count = 0
		}
		s.adminMu.Unlock()
		writeErr(w, http.StatusUnauthorized, "密码不正确")
		return
	}
	s.adminMu.Lock()
	delete(s.adminFails, ip)
	token := randHex(32)
	s.adminTokens[token] = time.Now().Add(adminTokenTTL)
	s.adminMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token": token})
}

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	token := strings.TrimSpace(r.Header.Get("X-Admin-Token"))
	s.adminMu.Lock()
	exp, ok := s.adminTokens[token]
	if ok && time.Now().After(exp) {
		delete(s.adminTokens, token)
		ok = false
	}
	s.adminMu.Unlock()
	if !ok {
		writeErr(w, http.StatusUnauthorized, "管理员未登录或登录已失效")
		return false
	}
	return true
}

func (s *Server) handleAdminOverview(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	s.mu.Lock()
	overview := map[string]any{
		"ok":       true,
		"users":    len(s.store.Users),
		"messages": len(s.store.Messages),
		"groups":   len(s.store.Groups),
		"channels": len(s.store.Channels),
	}
	s.mu.Unlock()
	overview["online"] = s.hub.onlineCount()
	writeJSON(w, http.StatusOK, overview)
}

func (s *Server) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	s.mu.Lock()
	out := []map[string]any{}
	for _, u := range s.store.Users {
		out = append(out, map[string]any{
			"id": u.ID, "username": u.Username, "nickname": u.Nickname,
			"email": u.Email, "banned": u.Banned, "created_at": u.CreatedAt,
			"online": s.hub.isOnline(u.ID),
		})
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i]["id"].(int64) < out[j]["id"].(int64) })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAdminBan(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "用户 id 不正确")
		return
	}
	var req struct {
		Banned bool `json:"banned"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	s.mu.Lock()
	u, exists := s.store.Users[id]
	if !exists {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	u.Banned = req.Banned
	s.saveLocked()
	s.mu.Unlock()
	if req.Banned {
		s.hub.closeUser(id)
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminDeleteUser(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeErr(w, http.StatusBadRequest, "用户 id 不正确")
		return
	}
	s.mu.Lock()
	if _, exists := s.store.Users[id]; !exists {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "用户不存在")
		return
	}
	delete(s.store.Users, id)
	for tok, uid := range s.store.Tokens {
		if uid == id {
			delete(s.store.Tokens, tok)
		}
	}
	// 清其消息
	kept := s.store.Messages[:0]
	for _, m := range s.store.Messages {
		if m.SenderID != id {
			kept = append(kept, m)
		}
	}
	s.store.Messages = kept
	// 清成员关系:群(群主顺位转让,空群删除;官方群只移除成员)
	for gid, g := range s.store.Groups {
		if !containsID(g.Members, id) {
			continue
		}
		g.Members = removeID(g.Members, id)
		if gid != officialGroupID {
			if len(g.Members) == 0 {
				s.deleteChatLocked(gid)
				delete(s.store.Groups, gid)
			} else if g.OwnerID == id {
				g.OwnerID = g.Members[0]
			}
		}
	}
	// 频道:订阅移除;自有频道删除(含其消息)
	for cid, ch := range s.store.Channels {
		if ch.OwnerID == id {
			s.deleteChatLocked(cid)
			delete(s.store.Channels, cid)
		} else {
			ch.Subscribers = removeID(ch.Subscribers, id)
		}
	}
	// 私聊:整段删除
	for chatID := range s.store.DMs {
		if a, b, ok := parseDM(chatID); ok && (a == id || b == id) {
			s.deleteChatLocked(chatID)
		}
	}
	// 已读记录
	prefix := fmt.Sprintf("%d|", id)
	for k := range s.store.ReadPos {
		if strings.HasPrefix(k, prefix) {
			delete(s.store.ReadPos, k)
		}
	}
	s.saveLocked()
	s.mu.Unlock()
	s.hub.closeUser(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminGroups(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	s.mu.Lock()
	out := []map[string]any{}
	for _, g := range s.store.Groups {
		out = append(out, map[string]any{
			"id": g.ID, "name": g.Name, "owner_id": g.OwnerID,
			"members": append([]int64(nil), g.Members...), "member_count": len(g.Members),
			"created_at": g.CreatedAt,
		})
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i]["id"].(string) < out[j]["id"].(string) })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAdminDeleteGroup(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	id := r.PathValue("id")
	if id == officialGroupID {
		writeErr(w, http.StatusForbidden, "官方群聊不可删除")
		return
	}
	s.mu.Lock()
	if _, exists := s.store.Groups[id]; !exists {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "群不存在")
		return
	}
	s.deleteChatLocked(id)
	delete(s.store.Groups, id)
	s.saveLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminChannels(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	s.mu.Lock()
	out := []map[string]any{}
	for _, ch := range s.store.Channels {
		out = append(out, map[string]any{
			"id": ch.ID, "name": ch.Name, "desc": ch.Desc, "owner_id": ch.OwnerID,
			"subscribers": len(ch.Subscribers), "created_at": ch.CreatedAt,
		})
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i]["id"].(string) < out[j]["id"].(string) })
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleAdminDeleteChannel(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	id := r.PathValue("id")
	s.mu.Lock()
	if _, exists := s.store.Channels[id]; !exists {
		s.mu.Unlock()
		writeErr(w, http.StatusNotFound, "频道不存在")
		return
	}
	s.deleteChatLocked(id)
	delete(s.store.Channels, id)
	s.saveLocked()
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleAdminAnnounce(w http.ResponseWriter, r *http.Request) {
	if !s.requireAdmin(w, r) {
		return
	}
	var req struct {
		Text string `json:"text"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	text := strings.TrimSpace(req.Text)
	if text == "" || utf8.RuneCountInString(text) > maxTextRunes {
		writeErr(w, http.StatusBadRequest, "公告内容需为 1–2000 字")
		return
	}
	s.mu.Lock()
	m := &Message{
		ID:         s.store.NextMsgID,
		ChatID:     officialGroupID,
		SenderID:   0,
		SenderName: systemSenderName,
		Text:       text,
		At:         nowMs(),
	}
	s.store.NextMsgID++
	s.store.Messages = append(s.store.Messages, m)
	_, members, _ := s.chatInfoLocked(officialGroupID)
	view := s.messageViewLocked(m)
	s.saveLocked()
	s.mu.Unlock()
	s.hub.broadcast(members, map[string]any{"t": "message", "message": view})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": view})
}

// ---------------------------------------------------------------------------
// 静态托管
// ---------------------------------------------------------------------------

// webDir 定位前端目录:WEB_DIR > ./web > ../web > 可执行文件旁 web/../web。
func webDir() string {
	candidates := []string{}
	if d := strings.TrimSpace(os.Getenv("WEB_DIR")); d != "" {
		candidates = append(candidates, d)
	}
	candidates = append(candidates, "web", filepath.Join("..", "web"))
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates, filepath.Join(dir, "web"), filepath.Join(dir, "..", "web"))
	}
	for _, c := range candidates {
		if st, err := os.Stat(filepath.Join(c, "index.html")); err == nil && !st.IsDir() {
			return c
		}
	}
	// admin.html 单独存在时也认
	for _, c := range candidates {
		if st, err := os.Stat(filepath.Join(c, "admin.html")); err == nil && !st.IsDir() {
			return c
		}
	}
	return ""
}

const placeholderPage = `<!DOCTYPE html><html lang="zh-CN"><head><meta charset="utf-8"><title>聊天</title></head><body style="font-family:sans-serif;text-align:center;padding:40px"><h2>聊天服务运行中</h2><p>前端页面尚未部署。</p></body></html>`

func serveFileOrPlaceholder(w http.ResponseWriter, path string) {
	data, err := os.ReadFile(path)
	if err != nil {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(placeholderPage))
		return
	}
	ct := mime.TypeByExtension(filepath.Ext(path))
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(data)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if strings.HasPrefix(path, "/api/") {
		writeErr(w, http.StatusNotFound, "接口不存在")
		return
	}
	dir := webDir()
	if path == "/admin" || path == "/admin.html" {
		if dir != "" {
			serveFileOrPlaceholder(w, filepath.Join(dir, "admin.html"))
		} else {
			serveFileOrPlaceholder(w, "")
		}
		return
	}
	if dir != "" && path != "/" && path != "/index.html" {
		// web 目录下的真实文件(防路径穿越)
		clean := filepath.Clean("/" + path)
		full := filepath.Join(dir, clean)
		if strings.HasPrefix(full, filepath.Clean(dir)+string(os.PathSeparator)) {
			if st, err := os.Stat(full); err == nil && !st.IsDir() {
				serveFileOrPlaceholder(w, full)
				return
			}
		}
	}
	if dir != "" {
		serveFileOrPlaceholder(w, filepath.Join(dir, "index.html"))
	} else {
		serveFileOrPlaceholder(w, "")
	}
}

// ---------------------------------------------------------------------------
// WebSocket:连接枢纽
// ---------------------------------------------------------------------------

// pushConn 是可推送连接的统一接口(WebSocket 与 TCP 协议连接共用 hub)。
type pushConn interface {
	enqueue([]byte)
	enqueueJSON(v any)
	shutdown()
	getUserID() int64
}

type hub struct {
	mu    sync.Mutex
	conns map[int64]map[pushConn]bool // userID -> 连接集合
}

func newHub() *hub {
	return &hub{conns: make(map[int64]map[pushConn]bool)}
}

func (h *hub) add(c pushConn) (first bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	set, ok := h.conns[c.getUserID()]
	if !ok {
		set = make(map[pushConn]bool)
		h.conns[c.getUserID()] = set
	}
	first = len(set) == 0
	set[c] = true
	return first
}

func (h *hub) remove(c pushConn) (last bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	set, ok := h.conns[c.getUserID()]
	if !ok {
		return false
	}
	delete(set, c)
	if len(set) == 0 {
		delete(h.conns, c.getUserID())
		return true
	}
	return false
}

func (h *hub) isOnline(userID int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.conns[userID]) > 0
}

func (h *hub) onlineCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.conns)
}

func (h *hub) onlineUsers() []int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]int64, 0, len(h.conns))
	for id := range h.conns {
		out = append(out, id)
	}
	return out
}

// broadcast 把消息推给指定用户们的全部连接;慢连接直接断开。
func (h *hub) broadcast(userIDs []int64, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	h.mu.Lock()
	var targets []pushConn
	for _, id := range userIDs {
		for c := range h.conns[id] {
			targets = append(targets, c)
		}
	}
	h.mu.Unlock()
	for _, c := range targets {
		c.enqueue(data)
	}
}

// broadcastAll 推给全部在线用户(presence 用)。
func (h *hub) broadcastAll(payload any) {
	h.broadcast(h.onlineUsers(), payload)
}

func (h *hub) closeUser(userID int64) {
	h.mu.Lock()
	var targets []pushConn
	for c := range h.conns[userID] {
		targets = append(targets, c)
	}
	h.mu.Unlock()
	for _, c := range targets {
		c.shutdown()
	}
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimSpace(r.URL.Query().Get("token"))
	if token == "" {
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			token = strings.TrimSpace(h[len("Bearer "):])
		}
	}
	user, ok := s.userByToken(token)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "未登录或登录已失效")
		return
	}
	if user.Banned {
		writeErr(w, http.StatusForbidden, "账号已被封禁")
		return
	}
	conn, err := wsUpgrade(w, r)
	if err != nil {
		return // upgrade 已写响应
	}
	conn.userID = user.ID
	first := s.hub.add(conn)
	go conn.writePump()
	// 告知新连接当前在线名单,并向他人广播上线
	for _, id := range s.hub.onlineUsers() {
		conn.enqueueJSON(map[string]any{"t": "presence", "user_id": id, "online": true})
	}
	if first {
		s.hub.broadcastAll(map[string]any{"t": "presence", "user_id": user.ID, "online": true})
	}
	s.wsReadLoop(conn, user)
	if s.hub.remove(conn) {
		s.hub.broadcastAll(map[string]any{"t": "presence", "user_id": user.ID, "online": false})
	}
	conn.shutdown()
}

func (s *Server) wsReadLoop(conn *wsConn, user *User) {
	for {
		_, payload, err := conn.readMessage()
		if err != nil {
			return
		}
		if !s.handleClientCtl(conn, user, payload) {
			return
		}
	}
}

// handleClientCtl 处理客户端控制消息(send/read/ping),与 WS/TCP 共用;返回 false 表示应断开连接。
func (s *Server) handleClientCtl(conn pushConn, user *User, payload []byte) bool {
	{
		var msg struct {
			T        string `json:"t"`
			ChatID   string `json:"chat_id"`
			Text     string `json:"text"`
			Type     string `json:"type"`
			URL      string `json:"url"`
			FileName string `json:"file_name"`
			FileSize int64  `json:"file_size"`
		}
		if err := json.Unmarshal(payload, &msg); err != nil {
			return true
		}
		switch msg.T {
		case "send":
			// 每次发送前复查封禁(封禁会关连接,这里再兜一层)
			s.mu.Lock()
			banned := false
			if u, ok := s.store.Users[user.ID]; ok {
				banned = u.Banned
				user = u
			} else {
				banned = true
			}
			s.mu.Unlock()
			if banned {
				conn.enqueueJSON(map[string]any{"t": "error", "error": "账号已被封禁"})
				return false
			}
			_, status, errMsg := s.sendMessageMedia(user, msg.ChatID, msg.Text, msg.Type, msg.URL, msg.FileName, msg.FileSize)
			if status != http.StatusOK {
				conn.enqueueJSON(map[string]any{"t": "error", "error": errMsg, "chat_id": msg.ChatID})
			}
		case "read":
			chatID := normalizeChatID(strings.TrimSpace(msg.ChatID))
			s.mu.Lock()
			if s.canReadLocked(user.ID, chatID) {
				s.markReadLocked(user.ID, chatID)
				s.saveLocked()
			}
			s.mu.Unlock()
		case "ping":
			conn.enqueueJSON(map[string]any{"t": "pong"})
		}
		return true
	}
}

// ---------------------------------------------------------------------------
// WebSocket:RFC 6455 手写实现(握手/帧编解码/分片/ping-pong/close)
// ---------------------------------------------------------------------------

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

const (
	opContinuation = 0x0
	opText         = 0x1
	opBinary       = 0x2
	opClose        = 0x8
	opPing         = 0x9
	opPong         = 0xA
)

const (
	maxFramePayload   = 64 << 10
	maxMessagePayload = 64 << 10
	wsReadTimeout     = 75 * time.Second
	wsWriteTimeout    = 5 * time.Second
	wsPingEvery       = 25 * time.Second
)

var errWSClose = errors.New("websocket closed by peer")

type wsConn struct {
	nc     net.Conn
	br     *bufio.Reader
	send   chan []byte
	done   chan struct{}
	once   sync.Once
	wmu    sync.Mutex
	userID int64
}

func newWSConn(nc net.Conn, br *bufio.Reader) *wsConn {
	return &wsConn{nc: nc, br: br, send: make(chan []byte, 64), done: make(chan struct{})}
}

func (c *wsConn) shutdown() {
	c.once.Do(func() {
		close(c.done)
		c.nc.Close()
	})
}

func (c *wsConn) enqueue(data []byte) {
	select {
	case c.send <- data:
	case <-c.done:
	default:
		c.shutdown() // 慢客户端:断开,不阻塞广播
	}
}

func (c *wsConn) enqueueJSON(v any) {
	if data, err := json.Marshal(v); err == nil {
		c.enqueue(data)
	}
}

func (c *wsConn) getUserID() int64 { return c.userID }

// writeFrame 写一个 FIN 帧(服务端不掩码),带写超时。
func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.nc.SetWriteDeadline(time.Now().Add(wsWriteTimeout))
	n := len(payload)
	hlen := 2
	switch {
	case n < 126:
	case n < 65536:
		hlen = 4
	default:
		hlen = 10
	}
	buf := make([]byte, hlen+n)
	buf[0] = 0x80 | opcode
	switch hlen {
	case 2:
		buf[1] = byte(n)
	case 4:
		buf[1] = 126
		binary.BigEndian.PutUint16(buf[2:4], uint16(n))
	case 10:
		buf[1] = 127
		binary.BigEndian.PutUint64(buf[2:10], uint64(n))
	}
	copy(buf[hlen:], payload)
	_, err := c.nc.Write(buf)
	return err
}

// readFrame 读一帧:返回 fin、opcode、解掩码后的 payload。
func (c *wsConn) readFrame() (bool, byte, []byte, error) {
	_ = c.nc.SetReadDeadline(time.Now().Add(wsReadTimeout))
	var h [2]byte
	if _, err := io.ReadFull(c.br, h[:]); err != nil {
		return false, 0, nil, err
	}
	if h[0]&0x70 != 0 {
		return false, 0, nil, errors.New("RSV bits set")
	}
	fin := h[0]&0x80 != 0
	opcode := h[0] & 0x0F
	masked := h[1]&0x80 != 0
	length := uint64(h[1] & 0x7F)
	switch length {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(c.br, b[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(b[:])
	}
	if length > maxFramePayload {
		return false, 0, nil, errors.New("frame too large")
	}
	if opcode >= opClose && (!fin || length > 125) {
		return false, 0, nil, errors.New("invalid control frame")
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return fin, opcode, payload, nil
}

// readMessage 读一条完整消息(处理分片;ping 回 pong,close 回 close 后报错)。
func (c *wsConn) readMessage() (byte, []byte, error) {
	var buf []byte
	fragOpcode := byte(0)
	for {
		fin, opcode, payload, err := c.readFrame()
		if err != nil {
			return 0, nil, err
		}
		switch opcode {
		case opPing:
			_ = c.writeFrame(opPong, payload)
		case opPong:
			// 心跳回复,忽略(读超时已在 readFrame 刷新)
		case opClose:
			_ = c.writeFrame(opClose, payload)
			return 0, nil, errWSClose
		case opText, opBinary:
			if fragOpcode != 0 {
				return 0, nil, errors.New("new data frame during fragmented message")
			}
			if fin {
				return opcode, payload, nil
			}
			fragOpcode = opcode
			buf = append(buf[:0], payload...)
		case opContinuation:
			if fragOpcode == 0 {
				return 0, nil, errors.New("continuation frame without start")
			}
			buf = append(buf, payload...)
			if len(buf) > maxMessagePayload {
				return 0, nil, errors.New("message too large")
			}
			if fin {
				op := fragOpcode
				fragOpcode = 0
				return op, buf, nil
			}
		default:
			return 0, nil, fmt.Errorf("unknown opcode %d", opcode)
		}
	}
}

func (c *wsConn) writePump() {
	ticker := time.NewTicker(wsPingEvery)
	defer ticker.Stop()
	for {
		select {
		case msg := <-c.send:
			if err := c.writeFrame(opText, msg); err != nil {
				c.shutdown()
				return
			}
		case <-ticker.C:
			if err := c.writeFrame(opPing, nil); err != nil {
				c.shutdown()
				return
			}
		case <-c.done:
			return
		}
	}
}

// wsUpgrade 做 WebSocket 握手并劫持连接(不校验 Origin,APK WebView 跨源需要)。
func wsUpgrade(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		!strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") {
		http.Error(w, "not a websocket request", http.StatusBadRequest)
		return nil, errors.New("bad upgrade request")
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("missing key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return nil, errors.New("no hijacker")
	}
	nc, brw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	if tcp, ok := nc.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
	}
	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	_, err = fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
	if err == nil {
		err = brw.Flush()
	}
	if err != nil {
		nc.Close()
		return nil, err
	}
	return newWSConn(nc, brw.Reader), nil
}

// ---------------------------------------------------------------------------
// 入口
// ---------------------------------------------------------------------------

func main() {
	port := 26100
	if v := strings.TrimSpace(os.Getenv("PORT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n < 65536 {
			port = n
		} else {
			log.Printf("PORT 环境变量无效(%q),使用缺省端口 %d", v, port)
		}
	}
	dataPath := strings.TrimSpace(os.Getenv("DATA_FILE"))
	if dataPath == "" {
		dataPath = "data.json"
	}
	srv := newServer(dataPath)
	handler := gzipMiddleware(requireTLS(srv.handler()))
	httpSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		log.Fatalf("监听失败: %v", err)
	}
	cert, fp, err := loadOrCreateCert(filepath.Dir(dataPath))
	if err != nil {
		log.Fatalf("TLS 证书准备失败: %v", err)
	}
	log.Printf("聊天服务端启动:监听 0.0.0.0:%d,数据文件 %s", port, dataPath)
	log.Printf("TLS 证书 SHA-256 指纹: %s", fp)
	log.Fatal(httpSrv.Serve(&muxListener{Listener: ln, cert: cert, srv: srv, handler: handler}))
}

// muxListener 在同一端口分流:首字节 0x16 走 TLS;TLS 内按 ALPN 分流
// (chat-tcp/1 → TCP 协议连接,其余 → HTTPS);明文按 HTTP(仅探活放行)。
type muxListener struct {
	net.Listener
	cert    *tls.Certificate
	srv     *Server
	handler http.Handler
}

func (m *muxListener) Accept() (net.Conn, error) {
	for {
		c, err := m.Listener.Accept()
		if err != nil {
			return nil, err
		}
		br := bufio.NewReader(c)
		b, err := br.Peek(1)
		if err != nil {
			c.Close()
			continue
		}
		pc := &peekConn{Conn: c, r: br}
		if b[0] != 0x16 {
			return pc, nil
		}
		tc := tls.Server(pc, &tls.Config{
			Certificates: []tls.Certificate{*m.cert},
			MinVersion:   tls.VersionTLS12,
			NextProtos:   []string{"chat-tcp/1", "http/1.1"},
		})
		c.SetDeadline(time.Now().Add(10 * time.Second))
		if err := tc.Handshake(); err != nil {
			c.Close()
			continue
		}
		c.SetDeadline(time.Time{})
		if tc.ConnectionState().NegotiatedProtocol == "chat-tcp/1" {
			go m.srv.handleTCPConn(tc, m.handler)
			continue
		}
		return tc, nil
	}
}

// ---------------------------------------------------------------------------
// TCP 协议(ALPN chat-tcp/1):长度前缀帧,请求语义与 HTTP API 一致,见 TCP-PROTOCOL.md
// ---------------------------------------------------------------------------

const tcpMaxFrame = 40 << 20

type tcpConn struct {
	nc     net.Conn
	send   chan []byte
	done   chan struct{}
	once   sync.Once
	wmu    sync.Mutex
	userID int64
	user   *User
}

func (c *tcpConn) getUserID() int64 { return c.userID }

func (c *tcpConn) shutdown() {
	c.once.Do(func() {
		close(c.done)
		c.nc.Close()
	})
}

func (c *tcpConn) enqueue(data []byte) {
	select {
	case c.send <- data:
	case <-c.done:
	default:
		c.shutdown()
	}
}

func (c *tcpConn) enqueueJSON(v any) {
	if data, err := json.Marshal(v); err == nil {
		c.enqueue(data)
	}
}

func (c *tcpConn) writeFrame(head any, payload []byte) error {
	headJSON, err := json.Marshal(head)
	if err != nil {
		return err
	}
	total := 4 + len(headJSON) + len(payload)
	buf := make([]byte, 0, 4+total)
	var tmp [4]byte
	binary.BigEndian.PutUint32(tmp[:], uint32(total))
	buf = append(buf, tmp[:]...)
	binary.BigEndian.PutUint32(tmp[:], uint32(len(headJSON)))
	buf = append(buf, tmp[:]...)
	buf = append(buf, headJSON...)
	buf = append(buf, payload...)
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.nc.SetWriteDeadline(time.Now().Add(30 * time.Second))
	_, err = c.nc.Write(buf)
	return err
}

func (c *tcpConn) writePump() {
	for {
		select {
		case data := <-c.send:
			if err := c.writeFrame(map[string]any{"push": true}, data); err != nil {
				c.shutdown()
				return
			}
		case <-c.done:
			return
		}
	}
}

func readTCPFrame(r io.Reader) (head map[string]any, payload []byte, err error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, nil, err
	}
	total := binary.BigEndian.Uint32(lenBuf[:])
	if total < 4 || total > tcpMaxFrame {
		return nil, nil, fmt.Errorf("帧长非法: %d", total)
	}
	body := make([]byte, total)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, nil, err
	}
	headLen := binary.BigEndian.Uint32(body[:4])
	if int(headLen) > len(body)-4 {
		return nil, nil, fmt.Errorf("头长非法: %d", headLen)
	}
	if err := json.Unmarshal(body[4:4+headLen], &head); err != nil {
		return nil, nil, err
	}
	return head, body[4+headLen:], nil
}

func (s *Server) handleTCPConn(nc net.Conn, handler http.Handler) {
	c := &tcpConn{nc: nc, send: make(chan []byte, 64), done: make(chan struct{})}
	go c.writePump()
	registered := false
	defer func() {
		if registered && s.hub.remove(c) {
			s.hub.broadcastAll(map[string]any{"t": "presence", "user_id": c.userID, "online": false})
		}
		c.shutdown()
	}()
	for {
		nc.SetReadDeadline(time.Now().Add(90 * time.Second))
		head, payload, err := readTCPFrame(nc)
		if err != nil {
			return
		}
		if ctl, _ := head["ctl"].(bool); ctl {
			var m struct {
				T     string `json:"t"`
				Token string `json:"token"`
			}
			if err := json.Unmarshal(payload, &m); err != nil {
				continue
			}
			if m.T == "auth" {
				user, ok := s.userByToken(strings.TrimSpace(m.Token))
				if !ok || user.Banned {
					c.enqueueJSON(map[string]any{"t": "auth_expired"})
					return
				}
				c.user = user
				c.userID = user.ID
				first := s.hub.add(c)
				registered = true
				for _, id := range s.hub.onlineUsers() {
					c.enqueueJSON(map[string]any{"t": "presence", "user_id": id, "online": true})
				}
				if first {
					s.hub.broadcastAll(map[string]any{"t": "presence", "user_id": user.ID, "online": true})
				}
				continue
			}
			if m.T == "ping" {
				c.enqueueJSON(map[string]any{"t": "pong"})
				continue
			}
			if c.user == nil {
				c.enqueueJSON(map[string]any{"t": "error", "error": "未登录"})
				continue
			}
			if !s.handleClientCtl(c, c.user, payload) {
				return
			}
			continue
		}
		// 请求帧:内部转发到同一套 HTTP 业务逻辑
		idf, _ := head["id"].(float64)
		method, _ := head["method"].(string)
		path, _ := head["path"].(string)
		token, _ := head["token"].(string)
		ct, _ := head["content_type"].(string)
		if method == "" || path == "" {
			continue
		}
		req, err := http.NewRequest(method, "https://tcp.local"+path, strings.NewReader(string(payload)))
		if err != nil {
			continue
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		req.TLS = &tls.ConnectionState{}
		rec := &tcpRecorder{header: make(http.Header), status: http.StatusOK}
		handler.ServeHTTP(rec, req)
		respHead := map[string]any{"id": int64(idf), "status": rec.status, "content_type": rec.header.Get("Content-Type")}
		if err := c.writeFrame(respHead, rec.body); err != nil {
			return
		}
	}
}

// tcpRecorder 是最小 http.ResponseWriter(供 TCP 请求帧内部转发)。
type tcpRecorder struct {
	header http.Header
	status int
	body   []byte
}

func (r *tcpRecorder) Header() http.Header         { return r.header }
func (r *tcpRecorder) WriteHeader(status int)      { r.status = status }
func (r *tcpRecorder) Write(b []byte) (int, error) { r.body = append(r.body, b...); return len(b), nil }
func (r *tcpRecorder) Flush()                      {}

type peekConn struct {
	net.Conn
	r *bufio.Reader
}

func (p *peekConn) Read(b []byte) (int, error) { return p.r.Read(b) }

// requireTLS:明文连接只放行 /health(探活),其余一律拒绝,保证业务流量全部加密。
// 线路一经 Altare 域名边缘终止 TLS 后以明文转发,带 X-Forwarded-Proto: https,视为加密。
func requireTLS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encrypted := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") || r.Header.Get("CF-Ray") != ""
		if !encrypted && r.URL.Path != "/health" {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusForbidden)
			io.WriteString(w, `{"ok":false,"error":"请使用加密线路"}`)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// loadOrCreateCert 读取或生成自签证书(ECDSA P-256),存于数据文件同目录,返回证书与指纹。
func loadOrCreateCert(dir string) (*tls.Certificate, string, error) {
	certPath := filepath.Join(dir, "tls-cert.pem")
	keyPath := filepath.Join(dir, "tls-key.pem")
	if certPEM, err := os.ReadFile(certPath); err == nil {
		if keyPEM, err := os.ReadFile(keyPath); err == nil {
			if cert, err := tls.X509KeyPair(certPEM, keyPEM); err == nil {
				sum := sha256.Sum256(cert.Certificate[0])
				return &cert, hex.EncodeToString(sum[:]), nil
			}
		}
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), cryptorand.Reader)
	if err != nil {
		return nil, "", err
	}
	serial, err := cryptorand.Int(cryptorand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: "sg-sgp06.altare.global"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().AddDate(10, 0, 0),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"sg-sgp06.altare.global", "realistic-fps.go.altare.global", "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, "", err
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		return nil, "", err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	_ = os.WriteFile(certPath, certPEM, 0o644)
	_ = os.WriteFile(keyPath, keyPEM, 0o600)
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, "", err
	}
	sum := sha256.Sum256(der)
	return &cert, hex.EncodeToString(sum[:]), nil
}

// gzipMiddleware 对文本类响应做 gzip 压缩(跳过 WebSocket 与已压缩媒体)。
func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			next.ServeHTTP(w, r)
			return
		}
		gz := gzip.NewWriter(w)
		defer gz.Close()
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		next.ServeHTTP(&gzipWriter{ResponseWriter: w, w: gz}, r)
	})
}

type gzipWriter struct {
	http.ResponseWriter
	w io.Writer
}

func (g *gzipWriter) Write(b []byte) (int, error) {
	g.Header().Del("Content-Length")
	return g.w.Write(b)
}

func (g *gzipWriter) Flush() {
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
