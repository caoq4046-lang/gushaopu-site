// 《真实火线》联机服务端:单文件、只用 Go 标准库。
//
// 部署目标:Altare(Go 1.25,go run 启动),监听 0.0.0.0:$PORT(缺省 26100)。
// 协议:WebSocket(RFC 6455 手写实现,见文件后半部分)+ JSON 文本帧。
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
)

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
	SpawnX    float64
	SpawnZ    float64
	X, Z      float64
	Yaw       float64
	HP        int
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

type Game struct {
	mu           sync.Mutex
	players      map[int]*Player
	enemies      []*Enemy
	crates       []*Crate
	nextID       int
	startedAt    time.Time
	cratesResetA time.Time // 全部开启后重置时刻,零值=未排期
}

func newGame() *Game {
	g := &Game{
		players:   make(map[int]*Player),
		nextID:    1,
		startedAt: time.Now(),
	}
	for i, s := range enemySpawns {
		e := &Enemy{
			ID: i, SpawnX: s[0], SpawnZ: s[1], X: s[0], Z: s[1],
			HP: enemyMaxHP, Alive: true, State: "patrol",
			ShootCD: 0.5 + rand.Float64()*0.7,
		}
		g.pickWaypoint(e)
		g.enemies = append(g.enemies, e)
	}
	for i, p := range cratePositions {
		g.crates = append(g.crates, &Crate{ID: i, X: p[0], Z: p[1]})
	}
	return g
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
	if name == "" {
		name = fmt.Sprintf("玩家%d", g.nextID)
	}
	x, z := randomSpawn()
	p := &Player{
		ID: g.nextID, Name: name,
		X: x, Y: eyeHeight, Z: z,
		HP: playerMaxHP, Alive: true,
		conn: c,
	}
	g.nextID++
	c.playerID = p.ID
	g.players[p.ID] = p
	log.Printf("玩家加入: %s (id=%d), 当前在线 %d", p.Name, p.ID, len(g.players))
	return p
}

func (g *Game) removePlayer(id int) {
	g.mu.Lock()
	p, ok := g.players[id]
	if ok {
		delete(g.players, id)
		log.Printf("玩家离开: %s (id=%d), 当前在线 %d", p.Name, id, len(g.players))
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

// handleShoot 服务端射线判定:广播 shot,命中最近的存活敌人则扣血并广播 hit,
// 爆头(y>1.55)伤害 x2,打死广播 enemy_dead 并排期 20s 复活。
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
		if t, y, hit := rayHitEnemy(ox, oy, oz, dx, dy, dz, e); hit && t < hitT {
			hitEnemy, hitT, hitY = e, t, y
		}
	}
	if hitEnemy != nil {
		amount := dmg
		if hitY > headshotY {
			amount *= 2
		}
		hitEnemy.HP -= int(math.Round(amount))
		hitEnemy.AggroID = id
		hitEnemy.AggroTill = time.Now().Add(6 * time.Second)
		if hitEnemy.HP <= 0 {
			hitEnemy.HP = 0
			hitEnemy.Alive = false
			hitEnemy.State = "dead"
			hitEnemy.RespawnAt = time.Now().Add(enemyRespawn)
			hitEnemy.AggroID = 0
			events = append(events,
				event("hit", map[string]any{"enemy": hitEnemy.ID, "hp": 0, "by": id}),
				event("enemy_dead", map[string]any{"enemy": hitEnemy.ID, "by": id}),
			)
		} else {
			events = append(events,
				event("hit", map[string]any{"enemy": hitEnemy.ID, "hp": hitEnemy.HP, "by": id}))
		}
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
	if !ok || !p.Alive || crateID < 0 || crateID >= len(g.crates) {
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
	if !ok || !p.Alive || distXZ(p.X, p.Z, extractX, extractZ) > extractRadius {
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

// step 推进模拟 dt 秒,返回待广播事件。调用方须持有 g.mu。
func (g *Game) step(dt float64, now time.Time) []map[string]any {
	var events []map[string]any

	// 物资箱全部开启后 60s 重置
	if !g.cratesResetA.IsZero() && !now.Before(g.cratesResetA) {
		for _, c := range g.crates {
			c.Opened = false
		}
		g.cratesResetA = time.Time{}
	}

	// 玩家复活(死亡/撤离 5s 后,出生区满血)
	for _, p := range g.players {
		if !p.Alive && !p.RespawnAt.IsZero() && !now.Before(p.RespawnAt) {
			p.X, p.Z = randomSpawn()
			p.Y = eyeHeight
			p.HP = playerMaxHP
			p.Alive = true
			p.Extracted = false
			p.RespawnAt = time.Time{}
			// 协议外补充事件:告知客户端把本地玩家瞬移到 spawn;不认识的客户端忽略即可,
			// 也可凭 snapshot 里 alive 由 false 变 true + 位置跳变自行对齐。
			events = append(events, event("respawn", map[string]any{
				"player": p.ID,
				"spawn":  [3]float64{round2(p.X), eyeHeight, round2(p.Z)},
			}))
		}
	}

	for _, e := range g.enemies {
		if !e.Alive {
			if !now.Before(e.RespawnAt) {
				e.X, e.Z = e.SpawnX, e.SpawnZ
				e.HP = enemyMaxHP
				e.Alive = true
				e.State = "patrol"
				e.ShootCD = 0.5 + rand.Float64()*0.7
				g.pickWaypoint(e)
			}
			continue
		}

		// 选目标:被打后的仇恨目标优先,否则 35m 内最近的存活玩家
		var target *Player
		targetDist := math.Inf(1)
		if e.AggroID != 0 && now.Before(e.AggroTill) {
			if p, ok := g.players[e.AggroID]; ok && p.Alive {
				target = p
				targetDist = distXZ(e.X, e.Z, p.X, p.Z)
			}
		}
		if target == nil {
			e.AggroID = 0
			for _, p := range g.players {
				if !p.Alive {
					continue
				}
				if d := distXZ(e.X, e.Z, p.X, p.Z); d < enemySight && d < targetDist {
					target, targetDist = p, d
				}
			}
		}

		switch {
		case target != nil && targetDist < enemyShootRng:
			// 停下射击:每 0.9-1.4s 一发,命中率 15m 内 55%、更远 35%,伤害 8-16
			e.State = "attack"
			e.Yaw = yawFacing(target.X-e.X, target.Z-e.Z)
			e.ShootCD -= dt
			if e.ShootCD <= 0 {
				e.ShootCD = 0.9 + rand.Float64()*0.5
				hitChance := 0.35
				if targetDist <= 15 {
					hitChance = 0.55
				}
				if rand.Float64() < hitChance {
					dmg := 8 + rand.Intn(9)
					target.HP -= dmg
					if target.HP <= 0 {
						target.HP = 0
						target.Alive = false
						target.RespawnAt = now.Add(playerRespawn)
						events = append(events,
							event("player_hit", map[string]any{"player": target.ID, "hp": 0, "dmg": dmg}),
							event("player_dead", map[string]any{"player": target.ID}),
						)
					} else {
						events = append(events,
							event("player_hit", map[string]any{"player": target.ID, "hp": target.HP, "dmg": dmg}))
					}
				}
			}
		case target != nil:
			e.State = "chase"
			e.ShootCD = math.Max(e.ShootCD-dt, 0.3) // 进入射程后别立刻开火
			moveEnemy(e, target.X, target.Z, enemyChase, dt)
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
	X     float64 `json:"x"`
	Y     float64 `json:"y"`
	Z     float64 `json:"z"`
	Yaw   float64 `json:"yaw"`
	HP    int     `json:"hp"`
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
	T       string           `json:"t"`
	Players []snapshotPlayer `json:"players"`
	Enemies []snapshotEnemy  `json:"enemies"`
	Crates  []snapshotCrate  `json:"crates"`
}

func (g *Game) broadcastSnapshot() {
	g.mu.Lock()
	msg := snapshotMsg{
		T:       "snapshot",
		Players: make([]snapshotPlayer, 0, len(g.players)),
		Enemies: make([]snapshotEnemy, 0, len(g.enemies)),
		Crates:  make([]snapshotCrate, 0, len(g.crates)),
	}
	ids := make([]int, 0, len(g.players))
	for id := range g.players {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids {
		p := g.players[id]
		msg.Players = append(msg.Players, snapshotPlayer{
			ID: p.ID, Name: p.Name,
			X: round2(p.X), Y: round2(p.Y), Z: round2(p.Z),
			Yaw: round2(p.Yaw), Pitch: round2(p.Pitch),
			HP: p.HP, Alive: p.Alive, Extracted: p.Extracted,
		})
	}
	for _, e := range g.enemies {
		msg.Enemies = append(msg.Enemies, snapshotEnemy{
			ID: e.ID, X: round2(e.X), Y: 0, Z: round2(e.Z),
			Yaw: round2(e.Yaw), HP: e.HP, Alive: e.Alive, State: e.State,
		})
	}
	for _, c := range g.crates {
		msg.Crates = append(msg.Crates, snapshotCrate{
			ID: c.ID, X: c.X, Z: c.Z, Opened: c.Opened,
		})
	}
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
	game *Game
	done chan struct{}
	once sync.Once
}

func newServer() *Server {
	return &Server{game: newGame(), done: make(chan struct{})}
}

// run 10Hz 模拟 + snapshot 广播,直到 stop。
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
			s.game.mu.Lock()
			events := s.game.step(dt, now)
			s.game.mu.Unlock()
			for _, ev := range events {
				s.game.broadcastEvent(ev, 0)
			}
			s.game.broadcastSnapshot()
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
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		g := s.game
		g.mu.Lock()
		online := len(g.players)
		enemiesAlive := 0
		for _, e := range g.enemies {
			if e.Alive {
				enemiesAlive++
			}
		}
		cratesOpened := 0
		for _, c := range g.crates {
			if c.Opened {
				cratesOpened++
			}
		}
		uptime := time.Since(g.startedAt).Round(time.Second)
		g.mu.Unlock()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "《真实火线》联机服务端\n在线玩家: %d\n存活敌人: %d/%d\n已开物资箱: %d/%d\n运行时长: %s\nWebSocket: /ws\n健康检查: /health\n",
			online, enemiesAlive, len(enemySpawns), cratesOpened, len(cratePositions), uptime)
	})
	return mux
}

// ---------------------------------------------------------------------------
// 客户端会话:join/state/shoot/loot/extract/ping
// ---------------------------------------------------------------------------

type clientMsg struct {
	T     string          `json:"t"`
	Name  string          `json:"name"`
	X     float64         `json:"x"`
	Y     float64         `json:"y"`
	Z     float64         `json:"z"`
	Yaw   float64         `json:"yaw"`
	Pitch float64         `json:"pitch"`
	HP    int             `json:"hp"` // 忽略,以服务端为准
	OX    float64         `json:"ox"`
	OY    float64         `json:"oy"`
	OZ    float64         `json:"oz"`
	DX    float64         `json:"dx"`
	DY    float64         `json:"dy"`
	DZ    float64         `json:"dz"`
	Dmg   float64         `json:"dmg"`
	ID    *int            `json:"id"` // loot 的物资箱 id(指针区分缺省与 0)
	TS    json.RawMessage `json:"ts"` // ping 时间戳,原样回 pong
}

type welcomeMsg struct {
	T     string     `json:"t"`
	ID    int        `json:"id"`
	Name  string     `json:"name"`
	Spawn [3]float64 `json:"spawn"`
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
	defer func() {
		if joined {
			s.game.removePlayer(c.playerID)
		}
	}()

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
			p := s.game.addPlayer(cleanName(msg.Name), c)
			if p == nil {
				log.Printf("服务器满员,拒绝连接 (%s)", r.RemoteAddr)
				return
			}
			joined = true
			welcome, _ := json.Marshal(welcomeMsg{
				T: "welcome", ID: p.ID, Name: p.Name,
				Spawn: [3]float64{round2(p.X), eyeHeight, round2(p.Z)},
			})
			select {
			case c.send <- welcome:
			default:
				return
			}
			s.game.markReady(p.ID)
			s.game.broadcastEvent(event("join", map[string]any{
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
				s.game.handleState(c.playerID, &msg)
			}
		case "shoot":
			if joined {
				s.game.handleShoot(c.playerID, &msg)
			}
		case "loot":
			if joined && msg.ID != nil {
				s.game.handleLoot(c.playerID, *msg.ID)
			}
		case "extract":
			if joined {
				s.game.handleExtract(c.playerID)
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
	log.Printf("《真实火线》服务端启动:监听 0.0.0.0:%d (ws 路径 /ws,健康检查 /health)", port)
	log.Printf("世界:敌人 %d、物资箱 %d、撤离点 (%.0f,%.0f) 半径 %.0fm、snapshot 10Hz",
		len(enemySpawns), len(cratePositions), extractX, extractZ, extractRadius)
	log.Fatal(httpServer.ListenAndServe())
}
