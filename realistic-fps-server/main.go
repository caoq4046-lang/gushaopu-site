// 《真实火线》联机服务端 v2.0.0:单文件、只用 Go 标准库。
//
// 部署目标:Altare(Go 1.25,go run 启动),监听 0.0.0.0:$PORT(缺省 26100)。
// 协议 v2:WebSocket(RFC 6455 手写实现,见文件后半部分)+ JSON 文本帧。
// join 需带进服密码(服务端只存 SHA-256 哈希校验)与 mode;三个模式
// (extraction 搜打撤 / team5v5 团队竞技 / survival 生存波次)各是一个
// 独立房间/世界,互不干扰。同目录有 web/index.html 时静态托管网页版。
// 坐标系:x 东、z 南,地图 x∈[-60,60]、z∈[-50,50],地面 y=0。
// 玩家 y 为眼睛高度(约 1.7),敌人 y=0(脚底)。yaw 采用 Godot 约定:
// yaw=0 朝 -z(北),朝向向量 = (-sin(yaw), -cos(yaw))(xz 平面)。
//
// 服务端权威:敌人 AI、敌人射击、玩家血量、物资箱、撤离、复活都在服务端;
// 玩家位置以客户端 state 为准(只做地图范围钳制),state 里的 hp 忽略。
package main

import (
	"bufio"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ---------------------------------------------------------------------------
// 世界常量(与客户端地图一致)
// ---------------------------------------------------------------------------

const (
	mapMinX, mapMaxX = -60.0, 60.0
	mapMinZ, mapMaxZ = -50.0, 50.0

	eyeHeight     = 1.7
	playerMaxHP   = 100
	enemyMaxHP    = 100
	enemyRadius   = 0.5
	enemyHeight   = 1.8
	headshotY     = 1.55 // 命中点 y 高于此为爆头,伤害 x2
	enemyPatrol   = 1.6  // m/s
	enemyChase    = 3.4  // m/s
	enemySight    = 35.0 // 发现玩家距离
	enemyShootRng = 22.0 // 停下射击距离
	enemyRespawn  = 20 * time.Second
	playerRespawn = 5 * time.Second
	crateReset    = 60 * time.Second
	extractX      = 0.0
	extractZ      = 44.0
	extractRadius = 4.0
	lootRadius    = 4.0
	maxPlayers    = 32
	tickInterval  = 100 * time.Millisecond // 10Hz 模拟 + snapshot 广播

	// v2 协议与模式
	protocolVersion = 2
	modeExtraction  = "extraction"
	modeTeam5v5     = "team5v5"
	modeSurvival    = "survival"

	teamSize       = 5  // team5v5 每队人数(蓝队玩家不足由 AI 补满)
	targetScore    = 20 // team5v5 先到此分胜利
	aiRespawnTeam  = 5 * time.Second
	survivalBaseHP = 80 // 第 N 波敌人血量 = survivalBaseHP + 20*N
)

// serverPasswordSHA256 进服密码的 SHA-256 哈希(十六进制小写),明文不入代码。
// 环境变量 SERVER_PASSWORD_SHA256 可覆盖(测试注入临时密码哈希用)。
const serverPasswordSHA256 = "02d285e211b4aba3522bc413fda4a558427c5d0fad2c63de86303bfb06bb40a6"

// checkPassword 校验进服密码:SHA-256(password) 十六进制小写与期望哈希比对。
func checkPassword(password string) bool {
	expected := strings.ToLower(strings.TrimSpace(os.Getenv("SERVER_PASSWORD_SHA256")))
	if expected == "" {
		expected = serverPasswordSHA256
	}
	sum := sha256.Sum256([]byte(password))
	got := fmt.Sprintf("%x", sum)
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

// validMode 模式名是否合法;空字符串按缺省 extraction 处理(兼容旧客户端)。
func normalizeMode(m string) (string, bool) {
	switch strings.TrimSpace(m) {
	case "", modeExtraction:
		return modeExtraction, true
	case modeTeam5v5:
		return modeTeam5v5, true
	case modeSurvival:
		return modeSurvival, true
	}
	return "", false
}

// building 建筑矩形(x1,z1)-(x2,z2)。敌人/出生点/物资箱不放进内部。
type building struct {
	name   string
	x1, z1 float64
	x2, z2 float64
}

var buildings = []building{
	{"仓库A", -40, -35, -16, -15},
	{"仓库B", 14, -38, 42, -18},
	{"厂房", -12, -8, 16, 10},
	{"办公楼", 28, 8, 48, 28},
	{"小屋", -48, 12, -32, 26},
}

// enemySpawns 12 个敌人固定出生点,分散在地图中北部,均在建筑外。
var enemySpawns = [][2]float64{
	{-50, -40}, {-28, -42}, {-5, -30}, {5, -42},
	{28, -45}, {50, -30}, {-52, -5}, {-22, -5},
	{22, -2}, {52, 2}, {-20, 20}, {-5, -18},
}

// cratePositions 10 个物资箱固定位置,开阔处/贴墙边,均在建筑外。
var cratePositions = [][2]float64{
	{-41, -25}, // 仓库A 西墙外
	{-15, -25}, // 仓库A 东墙外
	{28, -17},  // 仓库B 南墙外
	{43, -28},  // 仓库B 东墙外
	{-13, 0},   // 厂房西墙外
	{17, 0},    // 厂房东墙外
	{0, 11},    // 厂房南墙外
	{27, 18},   // 办公楼西墙外
	{38, 29},   // 办公楼南墙外
	{-31, 19},  // 小屋东墙外
}

var lootItems = []string{"医疗包", "弹药箱", "防弹插板", "金条", "电子元件", "军用口粮"}

// ---------------------------------------------------------------------------
// 游戏状态
// ---------------------------------------------------------------------------

type Player struct {
	ID        int
	Name      string
	Team      string // team5v5 时为 "blue",其余模式为空
	X, Y, Z   float64
	Yaw       float64
	Pitch     float64
	HP        int
	Alive     bool
	Extracted bool
	RespawnAt time.Time
	conn      *Conn
	ready     bool // welcome 已入队后才接收广播,保证 welcome 是第一条消息
}

type Enemy struct {
	ID        int
	Name      string // team5v5 AI 名字,其余模式为空
	Team      string // team5v5 时 "blue"/"red",其余模式为空
	SpawnX    float64
	SpawnZ    float64
	X, Z      float64
	Yaw       float64
	HP        int
	MaxHP     int
	Alive     bool
	State     string // patrol|chase|attack|dead
	WaypointX float64
	WaypointZ float64
	HasWP     bool
	ShootCD   float64 // 距下一发子弹的秒数
	RespawnAt time.Time
	AggroID   int // 被打后追击的玩家 id,0=无
	AggroTill time.Time
}

type Crate struct {
	ID     int
	X, Z   float64
	Opened bool
}

// Game 一个模式房间的完整世界。三个模式各一个 Game,互不干扰。
type Game struct {
	mu           sync.Mutex
	mode         string
	tick         int64
	players      map[int]*Player
	enemies      []*Enemy
	crates       []*Crate
	nextID       int
	nextEnemyID  int
	startedAt    time.Time
	cratesResetA time.Time // 全部开启后重置时刻,零值=未排期

	// team5v5
	scoreBlue int
	scoreRed  int
	// survival
	wave int
}

func newGame(mode string) *Game {
	g := &Game{
		mode:      mode,
		players:   make(map[int]*Player),
		nextID:    1,
		startedAt: time.Now(),
	}
	switch mode {
	case modeTeam5v5:
		g.ensureTeamAILocked() // 无玩家时蓝红各 5 个 AI 先打着,玩家进来替换蓝队 AI
	case modeSurvival:
		g.wave = 1
		g.spawnWaveLocked(1)
	default: // extraction
		for i, s := range enemySpawns {
			e := &Enemy{
				ID: i, SpawnX: s[0], SpawnZ: s[1], X: s[0], Z: s[1],
				HP: enemyMaxHP, MaxHP: enemyMaxHP, Alive: true, State: "patrol",
				ShootCD: 0.5 + rand.Float64()*0.7,
			}
			g.pickWaypoint(e)
			g.enemies = append(g.enemies, e)
		}
		g.nextEnemyID = len(enemySpawns)
		for i, p := range cratePositions {
			g.crates = append(g.crates, &Crate{ID: i, X: p[0], Z: p[1]})
		}
	}
	return g
}

// teamSpawn team5v5 队伍出生点:蓝队南侧(z=40)、红队北侧(z=-44),横向排开。
func teamSpawn(team string, slot int) (float64, float64) {
	x := -16 + float64(slot%teamSize)*8
	if team == "red" {
		return x, -44
	}
	return x, 40
}

// ensureTeamAILocked 补齐/裁减 team5v5 AI:红队恒 5 个;蓝队 AI 补满至
// 蓝队总人数 5(玩家越多 AI 越少,玩家 >=5 时无蓝队 AI)。须持有 g.mu 或初始化期。
func (g *Game) ensureTeamAILocked() {
	count := func(team string) int {
		n := 0
		for _, e := range g.enemies {
			if e.Team == team {
				n++
			}
		}
		return n
	}
	spawn := func(team string) {
		slot := count(team)
		x, z := teamSpawn(team, slot)
		e := &Enemy{
			ID: g.nextEnemyID, Team: team,
			Name:   fmt.Sprintf("%sAI%d", map[string]string{"blue": "蓝队", "red": "红队"}[team], slot+1),
			SpawnX: x, SpawnZ: z, X: x, Z: z,
			HP: enemyMaxHP, MaxHP: enemyMaxHP, Alive: true, State: "patrol",
			ShootCD: 0.5 + rand.Float64()*0.7,
		}
		g.nextEnemyID++
		g.pickWaypoint(e)
		g.enemies = append(g.enemies, e)
	}
	for count("red") < teamSize {
		spawn("red")
	}
	wantBlue := teamSize - len(g.players)
	if wantBlue < 0 {
		wantBlue = 0
	}
	for count("blue") < wantBlue {
		spawn("blue")
	}
	for count("blue") > wantBlue {
		// 玩家加入顶替蓝队 AI:优先移除已死亡的,其次最后一个
		idx := -1
		for i, e := range g.enemies {
			if e.Team == "blue" && !e.Alive {
				idx = i
				break
			}
		}
		if idx < 0 {
			for i := len(g.enemies) - 1; i >= 0; i-- {
				if g.enemies[i].Team == "blue" {
					idx = i
					break
				}
			}
		}
		g.enemies = append(g.enemies[:idx], g.enemies[idx+1:]...)
	}
}

// waveEnemyCount 第 N 波敌人数量(递增,封顶 30)。
func waveEnemyCount(wave int) int {
	n := 4 + 2*wave
	if n > 30 {
		n = 30
	}
	return n
}

// waveEnemyHP 第 N 波敌人血量(递增)。
func waveEnemyHP(wave int) int {
	return survivalBaseHP + 20*wave
}

// spawnWaveLocked 生成一波 survival 敌人(替换上一波残骸)。须持有 g.mu 或初始化期。
func (g *Game) spawnWaveLocked(wave int) {
	g.wave = wave
	g.enemies = nil
	hp := waveEnemyHP(wave)
	for i := 0; i < waveEnemyCount(wave); i++ {
		s := enemySpawns[i%len(enemySpawns)]
		x := clamp(s[0]+(rand.Float64()*6-3), mapMinX+1, mapMaxX-1)
		z := clamp(s[1]+(rand.Float64()*6-3), mapMinZ+1, mapMaxZ-1)
		if insideBuilding(x, z, 0.5) {
			x, z = s[0], s[1]
		}
		e := &Enemy{
			ID: g.nextEnemyID, SpawnX: x, SpawnZ: z, X: x, Z: z,
			HP: hp, MaxHP: hp, Alive: true, State: "patrol",
			ShootCD: 0.5 + rand.Float64()*0.7,
		}
		g.nextEnemyID++
		g.pickWaypoint(e)
		g.enemies = append(g.enemies, e)
	}
}

// enemiesLeftLocked 存活敌人数(survival 的 enemies_left)。
func (g *Game) enemiesLeftLocked() int {
	n := 0
	for _, e := range g.enemies {
		if e.Alive {
			n++
		}
	}
	return n
}

// resetRoomLocked 房间无人时新玩家进来先重置对局状态,避免接手残局。须持有 g.mu。
func (g *Game) resetRoomLocked() {
	switch g.mode {
	case modeTeam5v5:
		g.scoreBlue, g.scoreRed = 0, 0
		g.resetTeamPositionsLocked()
	case modeSurvival:
		g.spawnWaveLocked(1)
	}
}

// resetTeamPositionsLocked team5v5 全员回出生点满血复活(比赛结束重置用)。须持有 g.mu。
func (g *Game) resetTeamPositionsLocked() []map[string]any {
	var events []map[string]any
	slot := 0
	ids := make([]int, 0, len(g.players))
	for id := range g.players {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		p := g.players[id]
		p.X, p.Z = teamSpawn("blue", slot)
		slot++
		p.Y = eyeHeight
		p.Yaw = 0
		p.HP = playerMaxHP
		p.Alive = true
		p.Extracted = false
		p.RespawnAt = time.Time{}
		events = append(events, event("respawn", map[string]any{
			"player": p.ID,
			"spawn":  [3]float64{round2(p.X), eyeHeight, round2(p.Z)},
		}))
	}
	blueSlot, redSlot := 0, 0
	for _, e := range g.enemies {
		if e.Team == "red" {
			e.SpawnX, e.SpawnZ = teamSpawn("red", redSlot)
			redSlot++
		} else {
			e.SpawnX, e.SpawnZ = teamSpawn("blue", blueSlot)
			blueSlot++
		}
		e.X, e.Z = e.SpawnX, e.SpawnZ
		e.HP = e.MaxHP
		e.Alive = true
		e.State = "patrol"
		e.AggroID = 0
		e.ShootCD = 0.5 + rand.Float64()*0.7
		g.pickWaypoint(e)
	}
	return events
}

// scoreEventLocked 当前比分事件。须持有 g.mu。
func (g *Game) scoreEventLocked() map[string]any {
	return event("score", map[string]any{
		"score_blue": g.scoreBlue, "score_red": g.scoreRed, "target_score": targetScore,
	})
}

// checkMatchEndLocked team5v5 任一队到达目标分:广播 match_end 并重置
// 比分与全员位置,返回待广播事件。须持有 g.mu。
func (g *Game) checkMatchEndLocked() []map[string]any {
	if g.mode != modeTeam5v5 || (g.scoreBlue < targetScore && g.scoreRed < targetScore) {
		return nil
	}
	winner := "blue"
	if g.scoreRed > g.scoreBlue {
		winner = "red"
	}
	events := []map[string]any{event("match_end", map[string]any{
		"winner": winner, "score_blue": g.scoreBlue, "score_red": g.scoreRed,
		"target_score": targetScore,
	})}
	g.scoreBlue, g.scoreRed = 0, 0
	events = append(events, g.resetTeamPositionsLocked()...)
	return events
}

// insideBuilding 点是否在任一建筑矩形内(pad 为外扩边距)。
func insideBuilding(x, z, pad float64) bool {
	for _, b := range buildings {
		if x > b.x1-pad && x < b.x2+pad && z > b.z1-pad && z < b.z2+pad {
			return true
		}
	}
	return false
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func distXZ(x1, z1, x2, z2 float64) float64 {
	return math.Hypot(x2-x1, z2-z1)
}

// yawFacing 返回朝向 (dx,dz) 的 yaw(Godot 约定:yaw=0 朝 -z)。
func yawFacing(dx, dz float64) float64 {
	return math.Atan2(-dx, -dz)
}

// randomSpawn 地图南侧出生区随机点(撤离点以北,建筑外)。
func randomSpawn() (float64, float64) {
	return -12 + rand.Float64()*24, 34 + rand.Float64()*4
}

func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, strings.TrimSpace(s))
	for utf8.RuneCountInString(s) > 16 {
		_, size := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-size]
	}
	return s
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// ---------------------------------------------------------------------------
// 玩家加入/离开/广播
// ---------------------------------------------------------------------------

// connsLocked 收集可接收广播的连接。调用方须持有 g.mu。
func (g *Game) connsLocked(excludeID int) []*Conn {
	conns := make([]*Conn, 0, len(g.players))
	for _, p := range g.players {
		if p.ready && p.conn != nil && p.ID != excludeID {
			conns = append(conns, p.conn)
		}
	}
	return conns
}

// sendToConns 非阻塞投递;队列满的慢客户端直接断开,不阻塞广播。
func sendToConns(conns []*Conn, data []byte) {
	for _, c := range conns {
		select {
		case c.send <- data:
		case <-c.done:
		default:
			log.Printf("客户端太慢,断开 (player id=%d)", c.playerID)
			c.shutdown()
		}
	}
}

// broadcastEvent 广播一条 {"t":"event",...}。excludeID=0 表示发给所有人。
func (g *Game) broadcastEvent(ev map[string]any, excludeID int) {
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	g.mu.Lock()
	conns := g.connsLocked(excludeID)
	g.mu.Unlock()
	sendToConns(conns, data)
}

func event(kind string, fields map[string]any) map[string]any {
	ev := map[string]any{"t": "event", "kind": kind}
	for k, v := range fields {
		ev[k] = v
	}
	return ev
}

// addPlayer 注册玩家。满员返回 nil。welcome 由调用方入队后置 ready。
func (g *Game) addPlayer(name string, c *Conn) *Player {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.players) >= maxPlayers {
		return nil
	}
	if len(g.players) == 0 {
		g.resetRoomLocked() // 空房间新开局,不接手上一局残局
	}
	if name == "" {
		name = fmt.Sprintf("玩家%d", g.nextID)
	}
	x, z := randomSpawn()
	team := ""
	if g.mode == modeTeam5v5 {
		team = "blue"
		x, z = teamSpawn("blue", len(g.players))
	}
	p := &Player{
		ID: g.nextID, Name: name, Team: team,
		X: x, Y: eyeHeight, Z: z,
		HP: playerMaxHP, Alive: true,
		conn: c,
	}
	g.nextID++
	if c != nil {
		c.playerID = p.ID
	}
	g.players[p.ID] = p
	if g.mode == modeTeam5v5 {
		g.ensureTeamAILocked() // 玩家顶替一个蓝队 AI
	}
	log.Printf("玩家加入: %s (id=%d, mode=%s), 当前房间在线 %d", p.Name, p.ID, g.mode, len(g.players))
	return p
}

func (g *Game) removePlayer(id int) {
	g.mu.Lock()
	p, ok := g.players[id]
	if ok {
		delete(g.players, id)
		if g.mode == modeTeam5v5 {
			g.ensureTeamAILocked() // 玩家离开,蓝队 AI 补回
		}
		log.Printf("玩家离开: %s (id=%d, mode=%s), 当前房间在线 %d", p.Name, id, g.mode, len(g.players))
	}
	g.mu.Unlock()
	if ok {
		g.broadcastEvent(event("leave", map[string]any{"player": id}), 0)
	}
}

func (g *Game) markReady(id int) {
	g.mu.Lock()
	if p, ok := g.players[id]; ok {
		p.ready = true
	}
	g.mu.Unlock()
}

// ---------------------------------------------------------------------------
// 客户端消息处理(位置/射击/拾取/撤离)
// ---------------------------------------------------------------------------

// handleState 位置以客户端为准,只钳制在地图范围内;hp 以服务端为准,忽略。
// 死亡/已撤离期间忽略位置更新,防止尸体移动、撤离后漂移。
func (g *Game) handleState(id int, m *clientMsg) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.players[id]
	if !ok || !p.Alive {
		return
	}
	p.X = clamp(m.X, mapMinX, mapMaxX)
	p.Y = clamp(m.Y, 0, 10)
	p.Z = clamp(m.Z, mapMinZ, mapMaxZ)
	p.Yaw = m.Yaw
	p.Pitch = clamp(m.Pitch, -1.55, 1.55)
}

// rayHitEnemy 射线与敌人竖直圆柱(半径 0.5、高 1.8)的求交。
// 返回命中距离 t 与命中点 y。方向须已归一化。
func rayHitEnemy(ox, oy, oz, dx, dy, dz float64, e *Enemy) (float64, float64, bool) {
	const maxRange = 160.0
	best := math.Inf(1)

	// 侧面:xz 平面射线-圆求交
	fx, fz := ox-e.X, oz-e.Z
	a := dx*dx + dz*dz
	if a > 1e-9 {
		b := 2 * (fx*dx + fz*dz)
		c := fx*fx + fz*fz - enemyRadius*enemyRadius
		if disc := b*b - 4*a*c; disc >= 0 {
			sq := math.Sqrt(disc)
			for _, t := range [2]float64{(-b - sq) / (2 * a), (-b + sq) / (2 * a)} {
				if t < 0 {
					continue
				}
				if y := oy + dy*t; y >= 0 && y <= enemyHeight && t < best {
					best = t
				}
			}
		}
	} else if fx*fx+fz*fz <= enemyRadius*enemyRadius {
		// 近垂直射击且 xz 在圆内:靠顶/底盖判定
	} else {
		return 0, 0, false
	}

	// 顶盖(y=1.8)与底盖(y=0):射线从上方斜射入时侧面交点 y 可能超高
	if math.Abs(dy) > 1e-9 {
		for _, capY := range [2]float64{enemyHeight, 0} {
			t := (capY - oy) / dy
			if t < 0 || t >= best {
				continue
			}
			hx, hz := ox+dx*t-e.X, oz+dz*t-e.Z
			if hx*hx+hz*hz <= enemyRadius*enemyRadius {
				best = t
			}
		}
	}

	if math.IsInf(best, 1) || best > maxRange {
		return 0, 0, false
	}
	return best, oy + dy*best, true
}

// damageEnemyLocked 对敌人/AI 造成伤害,返回待广播事件。须持有 g.mu。
// by 为击杀者玩家 id(0=AI 击杀),byTeam 为击杀者队伍(team5v5 计分用)。
// 死亡处理按模式:extraction 20s 复活;team5v5 计分+5s 复活(可能触发
// match_end 重置);survival 不复活,全灭则推进下一波并广播 wave 事件。
func (g *Game) damageEnemyLocked(e *Enemy, amount int, by int, byTeam string, now time.Time) []map[string]any {
	if !e.Alive {
		return nil
	}
	e.HP -= amount
	if by != 0 {
		e.AggroID = by
		e.AggroTill = now.Add(6 * time.Second)
	}
	if e.HP > 0 {
		return []map[string]any{event("hit", map[string]any{
			"enemy": e.ID, "hp": e.HP, "by": by, "team": e.Team,
		})}
	}
	e.HP = 0
	e.Alive = false
	e.State = "dead"
	e.AggroID = 0
	events := []map[string]any{
		event("hit", map[string]any{"enemy": e.ID, "hp": 0, "by": by, "team": e.Team}),
		event("enemy_dead", map[string]any{"enemy": e.ID, "by": by, "team": e.Team}),
	}
	switch g.mode {
	case modeTeam5v5:
		e.RespawnAt = now.Add(aiRespawnTeam)
		if e.Team == "red" {
			g.scoreBlue++
		} else {
			g.scoreRed++
		}
		events = append(events, g.scoreEventLocked())
		events = append(events, g.checkMatchEndLocked()...)
	case modeSurvival:
		e.RespawnAt = time.Time{} // 波次内不复活
		if g.enemiesLeftLocked() == 0 {
			next := g.wave + 1
			g.spawnWaveLocked(next)
			events = append(events, event("wave", map[string]any{
				"wave": next, "enemies": waveEnemyCount(next), "enemies_left": g.enemiesLeftLocked(),
			}))
		}
	default: // extraction
		e.RespawnAt = now.Add(enemyRespawn)
	}
	return events
}

// damagePlayerLocked 对玩家造成伤害,返回待广播事件。须持有 g.mu。
// byTeam 为攻击者队伍;team5v5 玩家被红队击杀时红队得分。
// 玩家死亡 5s 后复活(survival 的 player_dead 带 wave 作为结算信息)。
func (g *Game) damagePlayerLocked(p *Player, dmg int, byTeam string, now time.Time) []map[string]any {
	if !p.Alive {
		return nil
	}
	p.HP -= dmg
	if p.HP > 0 {
		return []map[string]any{event("player_hit", map[string]any{
			"player": p.ID, "hp": p.HP, "dmg": dmg,
		})}
	}
	p.HP = 0
	p.Alive = false
	p.RespawnAt = now.Add(playerRespawn)
	dead := map[string]any{"player": p.ID}
	if g.mode == modeSurvival {
		dead["wave"] = g.wave
	}
	events := []map[string]any{
		event("player_hit", map[string]any{"player": p.ID, "hp": 0, "dmg": dmg}),
		event("player_dead", dead),
	}
	if g.mode == modeTeam5v5 && byTeam == "red" {
		g.scoreRed++
		events = append(events, g.scoreEventLocked())
		events = append(events, g.checkMatchEndLocked()...)
	}
	return events
}

// handleShoot 服务端射线判定:广播 shot,命中最近的存活敌人则扣血并广播 hit,
// 爆头(y>1.55)伤害 x2。team5v5 只命中红队 AI(无友军伤害),击杀计分。
func (g *Game) handleShoot(id int, m *clientMsg) {
	dx, dy, dz := m.DX, m.DY, m.DZ
	l := math.Sqrt(dx*dx + dy*dy + dz*dz)
	if l < 1e-9 {
		return
	}
	dx, dy, dz = dx/l, dy/l, dz/l
	dmg := m.Dmg
	if dmg <= 0 {
		dmg = 34
	}
	dmg = clamp(dmg, 1, 100)

	g.mu.Lock()
	p, ok := g.players[id]
	if !ok || !p.Alive {
		g.mu.Unlock()
		return
	}
	ox, oy, oz := m.OX, m.OY, m.OZ
	// 起点离玩家本体太远视为异常,改用玩家位置(轻量防作弊)
	if math.Sqrt((ox-p.X)*(ox-p.X)+(oy-p.Y)*(oy-p.Y)+(oz-p.Z)*(oz-p.Z)) > 4 {
		ox, oy, oz = p.X, p.Y, p.Z
	}

	events := []map[string]any{event("shot", map[string]any{
		"by": id,
		"ox": round2(ox), "oy": round2(oy), "oz": round2(oz),
		"dx": round2(dx), "dy": round2(dy), "dz": round2(dz),
	})}

	var hitEnemy *Enemy
	hitT, hitY := math.Inf(1), 0.0
	for _, e := range g.enemies {
		if !e.Alive {
			continue
		}
		if g.mode == modeTeam5v5 && e.Team != "red" {
			continue // 无友军伤害:蓝队 AI 不可被玩家命中
		}
		if t, y, hit := rayHitEnemy(ox, oy, oz, dx, dy, dz, e); hit && t < hitT {
			hitEnemy, hitT, hitY = e, t, y
		}
	}
	if hitEnemy != nil {
		amount := dmg
		if hitY > headshotY {
			amount *= 2
		}
		events = append(events, g.damageEnemyLocked(
			hitEnemy, int(math.Round(amount)), id, p.Team, time.Now())...)
	}
	g.mu.Unlock()

	for _, ev := range events {
		g.broadcastEvent(ev, 0)
	}
}

// handleLoot 距离 <=4m 且未开启则开启:随机金币 60-300 + 随机物品,广播。
// 全部开启后 60s 重置。
func (g *Game) handleLoot(id int, crateID int) {
	g.mu.Lock()
	p, ok := g.players[id]
	if g.mode != modeExtraction || !ok || !p.Alive || crateID < 0 || crateID >= len(g.crates) {
		g.mu.Unlock()
		return
	}
	c := g.crates[crateID]
	if c.Opened || distXZ(p.X, p.Z, c.X, c.Z) > lootRadius {
		g.mu.Unlock()
		return
	}
	c.Opened = true
	coins := 60 + rand.Intn(241)
	item := lootItems[rand.Intn(len(lootItems))]
	allOpened := true
	for _, other := range g.crates {
		if !other.Opened {
			allOpened = false
			break
		}
	}
	if allOpened {
		g.cratesResetA = time.Now().Add(crateReset)
	}
	g.mu.Unlock()

	g.broadcastEvent(event("loot", map[string]any{
		"crate": crateID, "by": id, "coins": coins, "item": item,
	}), 0)
}

// handleExtract 在撤离点半径内且存活:广播 extracted,标记已撤离,5s 后重生。
func (g *Game) handleExtract(id int) {
	g.mu.Lock()
	p, ok := g.players[id]
	if g.mode != modeExtraction || !ok || !p.Alive || distXZ(p.X, p.Z, extractX, extractZ) > extractRadius {
		g.mu.Unlock()
		return
	}
	p.Alive = false
	p.Extracted = true
	p.RespawnAt = time.Now().Add(playerRespawn)
	g.mu.Unlock()

	g.broadcastEvent(event("extracted", map[string]any{"player": id}), 0)
}

// ---------------------------------------------------------------------------
// 模拟步进:敌人 AI、敌人射击、复活、物资箱重置
// ---------------------------------------------------------------------------

// pickWaypoint 在出生点半径 8-15m 内选巡逻路点(建筑外、地图内)。须持有 g.mu 或初始化期。
func (g *Game) pickWaypoint(e *Enemy) {
	for i := 0; i < 24; i++ {
		ang := rand.Float64() * 2 * math.Pi
		r := 8 + rand.Float64()*7
		x := clamp(e.SpawnX+math.Cos(ang)*r, mapMinX+1, mapMaxX-1)
		z := clamp(e.SpawnZ+math.Sin(ang)*r, mapMinZ+1, mapMaxZ-1)
		if !insideBuilding(x, z, 1) {
			e.WaypointX, e.WaypointZ, e.HasWP = x, z, true
			return
		}
	}
	e.WaypointX, e.WaypointZ, e.HasWP = e.SpawnX, e.SpawnZ, true
}

// moveEnemy 朝目标移动一步;下一步进建筑则尝试沿单轴滑动,都不行返回 false(被挡)。
func moveEnemy(e *Enemy, tx, tz, speed, dt float64) bool {
	dx, dz := tx-e.X, tz-e.Z
	d := math.Hypot(dx, dz)
	if d < 1e-6 {
		return true
	}
	step := math.Min(speed*dt, d)
	nx, nz := e.X+dx/d*step, e.Z+dz/d*step
	nx = clamp(nx, mapMinX+0.5, mapMaxX-0.5)
	nz = clamp(nz, mapMinZ+0.5, mapMaxZ-0.5)
	switch {
	case !insideBuilding(nx, nz, 0.5):
		e.X, e.Z = nx, nz
	case !insideBuilding(nx, e.Z, 0.5):
		e.X = nx
	case !insideBuilding(e.X, nz, 0.5):
		e.Z = nz
	default:
		return false
	}
	e.Yaw = yawFacing(dx, dz)
	return true
}

// combatTarget AI 的攻击目标:玩家或对方 AI 二选一。
type combatTarget struct {
	player *Player
	enemy  *Enemy
	x, z   float64
}

// pickTargetLocked 为敌人/AI 选目标,返回目标与距离。须持有 g.mu。
//   - extraction:仇恨优先,否则 35m 内最近存活玩家(原逻辑)。
//   - survival:仇恨优先,否则最近存活玩家(不限距离,波次主动进攻)。
//   - team5v5:最近的敌方单位(红队打玩家+蓝队 AI,蓝队 AI 打红队 AI),
//     不限距离,双方主动推进交火。
func (g *Game) pickTargetLocked(e *Enemy, now time.Time) (*combatTarget, float64) {
	if g.mode == modeTeam5v5 {
		var best *combatTarget
		bestDist := math.Inf(1)
		consider := func(t *combatTarget) {
			if d := distXZ(e.X, e.Z, t.x, t.z); d < bestDist {
				best, bestDist = t, d
			}
		}
		if e.Team == "red" {
			for _, p := range g.players {
				if p.Alive {
					consider(&combatTarget{player: p, x: p.X, z: p.Z})
				}
			}
		}
		for _, o := range g.enemies {
			if o.Alive && o.Team != "" && o.Team != e.Team {
				consider(&combatTarget{enemy: o, x: o.X, z: o.Z})
			}
		}
		return best, bestDist
	}

	// extraction / survival:目标是玩家
	if e.AggroID != 0 && now.Before(e.AggroTill) {
		if p, ok := g.players[e.AggroID]; ok && p.Alive {
			return &combatTarget{player: p, x: p.X, z: p.Z}, distXZ(e.X, e.Z, p.X, p.Z)
		}
	}
	e.AggroID = 0
	var best *Player
	bestDist := math.Inf(1)
	for _, p := range g.players {
		if !p.Alive {
			continue
		}
		if d := distXZ(e.X, e.Z, p.X, p.Z); d < bestDist && (g.mode == modeSurvival || d < enemySight) {
			best, bestDist = p, d
		}
	}
	if best == nil {
		return nil, math.Inf(1)
	}
	return &combatTarget{player: best, x: best.X, z: best.Z}, bestDist
}

// step 推进模拟 dt 秒,返回待广播事件。调用方须持有 g.mu。
func (g *Game) step(dt float64, now time.Time) []map[string]any {
	g.tick++
	var events []map[string]any

	// 物资箱全部开启后 60s 重置(extraction)
	if !g.cratesResetA.IsZero() && !now.Before(g.cratesResetA) {
		for _, c := range g.crates {
			c.Opened = false
		}
		g.cratesResetA = time.Time{}
	}

	// 玩家复活(死亡/撤离 5s 后,出生区满血;team5v5 回蓝队出生点)
	for _, p := range g.players {
		if !p.Alive && !p.RespawnAt.IsZero() && !now.Before(p.RespawnAt) {
			if g.mode == modeTeam5v5 {
				p.X, p.Z = teamSpawn("blue", p.ID)
			} else {
				p.X, p.Z = randomSpawn()
			}
			p.Y = eyeHeight
			p.HP = playerMaxHP
			p.Alive = true
			p.Extracted = false
			p.RespawnAt = time.Time{}
			// 补充事件:告知客户端把本地玩家瞬移到 spawn;不认识的客户端忽略即可,
			// 也可凭 snapshot 里 alive 由 false 变 true + 位置跳变自行对齐。
			events = append(events, event("respawn", map[string]any{
				"player": p.ID,
				"spawn":  [3]float64{round2(p.X), eyeHeight, round2(p.Z)},
			}))
		}
	}

	for _, e := range g.enemies {
		if !e.Alive {
			// survival 波次内不复活(RespawnAt 为零值);其余模式到时回出生点满血
			if g.mode != modeSurvival && !e.RespawnAt.IsZero() && !now.Before(e.RespawnAt) {
				e.X, e.Z = e.SpawnX, e.SpawnZ
				e.HP = e.MaxHP
				e.Alive = true
				e.State = "patrol"
				e.ShootCD = 0.5 + rand.Float64()*0.7
				g.pickWaypoint(e)
			}
			continue
		}

		target, targetDist := g.pickTargetLocked(e, now)

		switch {
		case target != nil && targetDist < enemyShootRng:
			// 停下射击:每 0.9-1.4s 一发,命中率 15m 内 55%、更远 35%,伤害 8-16
			e.State = "attack"
			e.Yaw = yawFacing(target.x-e.X, target.z-e.Z)
			e.ShootCD -= dt
			if e.ShootCD <= 0 {
				e.ShootCD = 0.9 + rand.Float64()*0.5
				hitChance := 0.35
				if targetDist <= 15 {
					hitChance = 0.55
				}
				if rand.Float64() < hitChance {
					dmg := 8 + rand.Intn(9)
					if target.player != nil {
						events = append(events, g.damagePlayerLocked(target.player, dmg, e.Team, now)...)
					} else if target.enemy != nil {
						events = append(events, g.damageEnemyLocked(target.enemy, dmg, 0, e.Team, now)...)
					}
				}
			}
		case target != nil:
			e.State = "chase"
			e.ShootCD = math.Max(e.ShootCD-dt, 0.3) // 进入射程后别立刻开火
			moveEnemy(e, target.x, target.z, enemyChase, dt)
		default:
			e.State = "patrol"
			if !e.HasWP || distXZ(e.X, e.Z, e.WaypointX, e.WaypointZ) < 1 {
				g.pickWaypoint(e)
			}
			if !moveEnemy(e, e.WaypointX, e.WaypointZ, enemyPatrol, dt) {
				g.pickWaypoint(e) // 被建筑挡住,换路点绕行
			}
		}
	}
	return events
}

// ---------------------------------------------------------------------------
// Snapshot(10Hz 广播)
// ---------------------------------------------------------------------------

type snapshotPlayer struct {
	ID        int     `json:"id"`
	Name      string  `json:"name"`
	Team      string  `json:"team,omitempty"` // team5v5: "blue"
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	Z         float64 `json:"z"`
	Yaw       float64 `json:"yaw"`
	Pitch     float64 `json:"pitch"`
	HP        int     `json:"hp"`
	Alive     bool    `json:"alive"`
	Extracted bool    `json:"extracted"`
}

type snapshotEnemy struct {
	ID    int     `json:"id"`
	Name  string  `json:"name,omitempty"` // team5v5 AI 名字
	Team  string  `json:"team,omitempty"` // team5v5: "blue"/"red"
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Z     float64 `json:"z"`
	Yaw   float64 `json:"yaw"`
	HP    int     `json:"hp"`
	MaxHP int     `json:"max_hp"`
	Alive bool    `json:"alive"`
	State string  `json:"state"`
}

type snapshotCrate struct {
	ID     int     `json:"id"`
	X      float64 `json:"x"`
	Z      float64 `json:"z"`
	Opened bool    `json:"opened"`
}

type snapshotMsg struct {
	T            string `json:"t"`
	Mode         string `json:"mode"`
	Tick         int64  `json:"tick"`
	PlayersCount int    `json:"players_count"`
	// team5v5 模式状态(指针+omitempty:0 分也照常输出,其他模式不出现)
	ScoreBlue   *int `json:"score_blue,omitempty"`
	ScoreRed    *int `json:"score_red,omitempty"`
	TargetScore *int `json:"target_score,omitempty"`
	// survival 模式状态
	Wave        *int `json:"wave,omitempty"`
	EnemiesLeft *int `json:"enemies_left,omitempty"`

	Players []snapshotPlayer `json:"players"`
	Enemies []snapshotEnemy  `json:"enemies"`
	Crates  []snapshotCrate  `json:"crates"`
}

// snapshotLocked 构建当前房间 snapshot。须持有 g.mu。
func (g *Game) snapshotLocked() snapshotMsg {
	msg := snapshotMsg{
		T:            "snapshot",
		Mode:         g.mode,
		Tick:         g.tick,
		PlayersCount: len(g.players),
		Players:      make([]snapshotPlayer, 0, len(g.players)),
		Enemies:      make([]snapshotEnemy, 0, len(g.enemies)),
		Crates:       make([]snapshotCrate, 0, len(g.crates)),
	}
	switch g.mode {
	case modeTeam5v5:
		sb, sr, ts := g.scoreBlue, g.scoreRed, targetScore
		msg.ScoreBlue, msg.ScoreRed, msg.TargetScore = &sb, &sr, &ts
	case modeSurvival:
		w, left := g.wave, g.enemiesLeftLocked()
		msg.Wave, msg.EnemiesLeft = &w, &left
	}
	ids := make([]int, 0, len(g.players))
	for id := range g.players {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		p := g.players[id]
		msg.Players = append(msg.Players, snapshotPlayer{
			ID: p.ID, Name: p.Name, Team: p.Team,
			X: round2(p.X), Y: round2(p.Y), Z: round2(p.Z),
			Yaw: round2(p.Yaw), Pitch: round2(p.Pitch),
			HP: p.HP, Alive: p.Alive, Extracted: p.Extracted,
		})
	}
	for _, e := range g.enemies {
		msg.Enemies = append(msg.Enemies, snapshotEnemy{
			ID: e.ID, Name: e.Name, Team: e.Team,
			X: round2(e.X), Y: 0, Z: round2(e.Z),
			Yaw: round2(e.Yaw), HP: e.HP, MaxHP: e.MaxHP, Alive: e.Alive, State: e.State,
		})
	}
	for _, c := range g.crates {
		msg.Crates = append(msg.Crates, snapshotCrate{
			ID: c.ID, X: c.X, Z: c.Z, Opened: c.Opened,
		})
	}
	return msg
}

func (g *Game) broadcastSnapshot() {
	g.mu.Lock()
	msg := g.snapshotLocked()
	conns := g.connsLocked(0)
	g.mu.Unlock()

	if len(conns) == 0 {
		return
	}
	data, err := json.Marshal(msg)
	if err != nil {
		return
	}
	sendToConns(conns, data)
}

// ---------------------------------------------------------------------------
// HTTP 服务与主循环
// ---------------------------------------------------------------------------

type Server struct {
	rooms     map[string]*Game // mode -> 独立房间/世界
	webDir    string           // 网页版静态目录(含 index.html 时托管)
	startedAt time.Time
	done      chan struct{}
	once      sync.Once
}

func newServer() *Server {
	return &Server{
		rooms: map[string]*Game{
			modeExtraction: newGame(modeExtraction),
			modeTeam5v5:    newGame(modeTeam5v5),
			modeSurvival:   newGame(modeSurvival),
		},
		webDir:    "web",
		startedAt: time.Now(),
		done:      make(chan struct{}),
	}
}

// run 10Hz 推进三个房间的模拟 + snapshot 广播,直到 stop。
func (s *Server) run() {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	last := time.Now()
	for {
		select {
		case <-s.done:
			return
		case now := <-ticker.C:
			dt := now.Sub(last).Seconds()
			last = now
			if dt > 0.25 {
				dt = 0.25
			}
			for _, g := range s.rooms {
				g.mu.Lock()
				events := g.step(dt, now)
				g.mu.Unlock()
				for _, ev := range events {
					g.broadcastEvent(ev, 0)
				}
				g.broadcastSnapshot()
			}
		}
	}
}

func (s *Server) stop() {
	s.once.Do(func() { close(s.done) })
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		s.handleWS(w, r)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if s.serveWeb(w, r) {
			return // web/ 网页版托管已处理
		}
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		var sb strings.Builder
		total := 0
		for _, mode := range []string{modeExtraction, modeTeam5v5, modeSurvival} {
			g := s.rooms[mode]
			g.mu.Lock()
			online := len(g.players)
			total += online
			fmt.Fprintf(&sb, "%s 房间: %d 人 (tick %d)\n", mode, online, g.tick)
			g.mu.Unlock()
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "《真实火线》联机服务端 v2.0.0 (协议 v%d)\n在线玩家: %d\n%s运行时长: %s\nWebSocket: /ws\n健康检查: /health\n",
			protocolVersion, total, sb.String(), time.Since(s.startedAt).Round(time.Second))
	})
	return mux
}

// webMIME 静态资源 MIME(覆盖 Godot 网页导出产物)。
var webMIME = map[string]string{
	".html": "text/html; charset=utf-8",
	".js":   "text/javascript; charset=utf-8",
	".mjs":  "text/javascript; charset=utf-8",
	".wasm": "application/wasm",
	".pck":  "application/octet-stream",
	".css":  "text/css; charset=utf-8",
	".json": "application/json",
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".svg":  "image/svg+xml",
	".ico":  "image/x-icon",
	".txt":  "text/plain; charset=utf-8",
	".mp3":  "audio/mpeg",
	".ogg":  "audio/ogg",
	".wav":  "audio/wav",
}

// serveWeb webDir 存在且含 index.html 时托管静态文件,返回 true 表示已处理
// (含 404/拒绝)。无 web/ 时返回 false,根路径走状态页。防目录穿越:
// 清洗路径后校验目标仍在 webDir 内,含 .. 段的请求直接拒绝。
func (s *Server) serveWeb(w http.ResponseWriter, r *http.Request) bool {
	indexPath := filepath.Join(s.webDir, "index.html")
	if st, err := os.Stat(indexPath); err != nil || st.IsDir() {
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return true
	}
	// 目录穿越拒绝:原始路径含 .. 段(含编码形式解码后)一律 403
	for _, seg := range strings.Split(r.URL.Path, "/") {
		if seg == ".." {
			http.Error(w, "forbidden", http.StatusForbidden)
			return true
		}
	}
	clean := path.Clean("/" + r.URL.Path)
	webAbs, err := filepath.Abs(s.webDir)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return true
	}
	target := filepath.Join(webAbs, filepath.FromSlash(strings.TrimPrefix(clean, "/")))
	if target != webAbs && !strings.HasPrefix(target, webAbs+string(filepath.Separator)) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return true
	}
	st, err := os.Stat(target)
	if err == nil && st.IsDir() {
		target = filepath.Join(target, "index.html")
		st, err = os.Stat(target)
	}
	if err != nil || st.IsDir() {
		http.NotFound(w, r)
		return true
	}
	f, err := os.Open(target)
	if err != nil {
		http.NotFound(w, r)
		return true
	}
	defer f.Close()
	if ct, ok := webMIME[strings.ToLower(filepath.Ext(target))]; ok {
		w.Header().Set("Content-Type", ct)
	}
	// Godot 网页版需要跨源隔离(SharedArrayBuffer);index 不缓存保证拿新版
	w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
	w.Header().Set("Cross-Origin-Embedder-Policy", "require-corp")
	if strings.HasSuffix(strings.ToLower(target), ".html") {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeContent(w, r, filepath.Base(target), st.ModTime(), f)
	return true
}

// ---------------------------------------------------------------------------
// 客户端会话:join/state/shoot/loot/extract/ping
// ---------------------------------------------------------------------------

type clientMsg struct {
	T        string          `json:"t"`
	Name     string          `json:"name"`
	Password string          `json:"password"` // join 进服密码(只校验哈希,不落日志)
	Mode     string          `json:"mode"`     // join 模式:extraction|team5v5|survival
	Version  int             `json:"version"`  // join 协议版本(v2)
	X        float64         `json:"x"`
	Y        float64         `json:"y"`
	Z        float64         `json:"z"`
	Yaw      float64         `json:"yaw"`
	Pitch    float64         `json:"pitch"`
	HP       int             `json:"hp"` // 忽略,以服务端为准
	OX       float64         `json:"ox"`
	OY       float64         `json:"oy"`
	OZ       float64         `json:"oz"`
	DX       float64         `json:"dx"`
	DY       float64         `json:"dy"`
	DZ       float64         `json:"dz"`
	Dmg      float64         `json:"dmg"`
	ID       *int            `json:"id"` // loot 的物资箱 id(指针区分缺省与 0)
	TS       json.RawMessage `json:"ts"` // ping 时间戳,原样回 pong
}

type welcomeMsg struct {
	T       string     `json:"t"`
	ID      int        `json:"id"`
	Name    string     `json:"name"`
	Spawn   [3]float64 `json:"spawn"`
	Mode    string     `json:"mode"`
	Tick    int64      `json:"tick"`
	Players int        `json:"players"` // 当前房间玩家数(含自己)
	Version int        `json:"version"`
	Team    string     `json:"team,omitempty"` // team5v5: "blue"
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	c, err := upgrade(w, r)
	if err != nil {
		log.Printf("ws upgrade 失败 (%s): %v", r.RemoteAddr, err)
		return
	}
	defer c.shutdown()
	go c.writePump()

	joined := false
	var room *Game // join 成功后所在的模式房间
	defer func() {
		if joined && room != nil {
			room.removePlayer(c.playerID)
		}
	}()
	// sendError 同步写一条 error 后由调用方关闭连接(保证客户端先收到错误再断开)
	sendError := func(code, message string) {
		data, _ := json.Marshal(map[string]any{
			"t": "error", "code": code, "message": message,
		})
		_ = c.writeFrame(opText, data)
	}

	for {
		opcode, raw, err := c.readMessage()
		if err != nil {
			return
		}
		if opcode != opText {
			continue // 二进制帧忽略
		}
		var msg clientMsg
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		switch msg.T {
		case "join":
			if joined {
				continue
			}
			if !checkPassword(msg.Password) {
				log.Printf("进服密码错误,拒绝加入 (%s)", r.RemoteAddr)
				sendError("bad_password", "进服密码错误")
				return
			}
			mode, ok := normalizeMode(msg.Mode)
			if !ok {
				log.Printf("未知模式 %q,拒绝加入 (%s)", msg.Mode, r.RemoteAddr)
				sendError("bad_mode", "未知游戏模式")
				return
			}
			room = s.rooms[mode]
			p := room.addPlayer(cleanName(msg.Name), c)
			if p == nil {
				log.Printf("房间满员,拒绝连接 (%s, mode=%s)", r.RemoteAddr, mode)
				sendError("room_full", "房间已满")
				return
			}
			joined = true
			room.mu.Lock()
			welcome, _ := json.Marshal(welcomeMsg{
				T: "welcome", ID: p.ID, Name: p.Name,
				Spawn:   [3]float64{round2(p.X), eyeHeight, round2(p.Z)},
				Mode:    mode,
				Tick:    room.tick,
				Players: len(room.players),
				Version: protocolVersion,
				Team:    p.Team,
			})
			room.mu.Unlock()
			select {
			case c.send <- welcome:
			default:
				return
			}
			room.markReady(p.ID)
			room.broadcastEvent(event("join", map[string]any{
				"player": p.ID, "name": p.Name,
			}), p.ID)
		case "ping":
			ts := msg.TS
			if len(ts) == 0 {
				ts = json.RawMessage("0")
			}
			pong, _ := json.Marshal(map[string]json.RawMessage{
				"t": json.RawMessage(`"pong"`), "ts": ts,
			})
			select {
			case c.send <- pong:
			case <-c.done:
				return
			default:
			}
		case "state":
			if joined {
				room.handleState(c.playerID, &msg)
			}
		case "shoot":
			if joined {
				room.handleShoot(c.playerID, &msg)
			}
		case "loot":
			if joined && msg.ID != nil {
				room.handleLoot(c.playerID, *msg.ID)
			}
		case "extract":
			if joined {
				room.handleExtract(c.playerID)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// 手写 RFC 6455 WebSocket(标准库):握手、掩码解码、分片帧、ping/pong、close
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
	maxFramePayload   = 64 << 10 // 单帧上限
	maxMessagePayload = 64 << 10 // 分片拼装后上限
	readTimeout       = 75 * time.Second
	writeTimeout      = 5 * time.Second
	serverPingEvery   = 20 * time.Second
)

var errWSClose = errors.New("websocket closed by peer")

type Conn struct {
	nc       net.Conn
	br       *bufio.Reader
	send     chan []byte
	done     chan struct{}
	once     sync.Once
	wmu      sync.Mutex // 串行化帧写入(writePump 与 pong/close 回复)
	playerID int
}

func newConn(nc net.Conn, br *bufio.Reader) *Conn {
	return &Conn{
		nc:   nc,
		br:   br,
		send: make(chan []byte, 64),
		done: make(chan struct{}),
	}
}

func (c *Conn) shutdown() {
	c.once.Do(func() {
		close(c.done)
		c.nc.Close()
	})
}

// writeFrame 写一个 FIN 帧。服务端帧不掩码。带写超时。
func (c *Conn) writeFrame(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_ = c.nc.SetWriteDeadline(time.Now().Add(writeTimeout))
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

// readFrame 读一帧,返回 fin、opcode、已解掩码的 payload。
// 客户端帧按 RFC 应带掩码;这里带掩码则解码,不带也接受(兼容手写客户端)。
func (c *Conn) readFrame() (bool, byte, []byte, error) {
	_ = c.nc.SetReadDeadline(time.Now().Add(readTimeout))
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

// readMessage 读一条完整消息(处理分片帧;期间穿插的 ping 回 pong、
// pong 忽略、close 回 close 帧后返回 errWSClose)。
func (c *Conn) readMessage() (byte, []byte, error) {
	var buf []byte
	fragOpcode := byte(0) // 0=不在分片中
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
			_ = c.writeFrame(opClose, payload) // close 握手回声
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

func (c *Conn) writePump() {
	ticker := time.NewTicker(serverPingEvery)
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

// upgrade 做 WebSocket 握手并劫持连接。
func upgrade(w http.ResponseWriter, r *http.Request) (*Conn, error) {
	if r.Method != http.MethodGet ||
		!strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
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
	return newConn(nc, brw.Reader), nil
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
			log.Printf("PORT 环境变量无效 (%q),使用缺省端口 %d", v, port)
		}
	}

	srv := newServer()
	go srv.run()

	httpServer := &http.Server{
		Addr:              fmt.Sprintf("0.0.0.0:%d", port),
		Handler:           srv.handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	log.Printf("《真实火线》服务端 v2.0.0 启动:监听 0.0.0.0:%d (ws 路径 /ws,健康检查 /health,协议 v%d,进服密码校验已启用)", port, protocolVersion)
	log.Printf("房间:%s(敌人 %d、物资箱 %d、撤离点 (%.0f,%.0f)) / %s(5v5 先到 %d 分) / %s(波次进攻),snapshot 10Hz;web/ 存在时托管网页版",
		modeExtraction, len(enemySpawns), len(cratePositions), extractX, extractZ, modeTeam5v5, targetScore, modeSurvival)
	log.Fatal(httpServer.ListenAndServe())
}
