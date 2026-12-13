// STEEL FRONTLINE(钢铁前线)联机服务端 v3.3.2:单文件、只用 Go 标准库。
//
// 部署目标:Altare(Go 1.25,go run 启动),监听 0.0.0.0:$PORT(缺省 26100)。
// 协议 v3:WebSocket(RFC 6455 手写实现,见文件后半部分)+ JSON 文本帧。
// 联机无密码(join 消息不含 password 字段),但必须带滑块验证
// token(captcha_token,purpose=join,见 /api/captcha);可带 map 选图
// (warehouse/port/mountain/city/desert/snow/jungle 共 7 图):空房间由
// 首个加入者定图,有人时跟随房间现有地图,welcome 回包带实际 map。
// 四个模式(extraction 搜打撤 / team5v5 团队竞技 / survival 生存波次 /
// battleroyale 大逃杀)各是一个独立房间/世界,互不干扰。
// 沙盒池:单进程内多沙盒(每沙盒独立一组 4 模式房间),初始 2 个、
// 上限 8 个、单沙盒容量 32 人;join/party_start 按负载分配(同模式
// 已有人的沙盒优先,避免拆散同一局;其余取人数+压力最闲者),全满
// 自动扩新沙盒,空的非初始沙盒回收。注意这是单进程多沙盒,不是
// 多台物理机;区域字段 region 固定为部署区"新加坡"。
// 体力/饱食服务端权威(冲刺/跳跃耗体力、饱食随时间下降、食物拾取
// 补充),大逃杀含毒圈收缩、AI 填充至 12 参战者、真人互射与结算。
// 管理员登录用独立管理员密码(只存 SHA-256 哈希)+ purpose=admin 验证码。
// 服务器压力评分 >= 阈值(缺省 85)或人数达上限时 join 回 busy 拒绝。
// 同目录有 web/index.html 时静态托管网页版。
// 坐标系:x 东、z 南,地图 x∈[-60,60]、z∈[-50,50],地面 y=0。
// 玩家 y 为眼睛高度(约 1.7),敌人 y=0(脚底)。yaw 采用 Godot 约定:
// yaw=0 朝 -z(北),朝向向量 = (-sin(yaw), -cos(yaw))(xz 平面)。
//
// 服务端权威:敌人 AI、敌人射击、玩家血量、物资箱、撤离、复活都在服务端;
// 玩家位置以客户端 state 为准(只做地图范围钳制),state 里的 hp 忽略。
package main

import (
	"bufio"
	"bytes"
	cryptorand "crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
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

	eyeHeight        = 1.7
	playerMaxHP      = 100
	enemyMaxHP       = 100
	enemyRadius      = 0.5
	playerRadius     = 0.4 // 玩家碰撞圆半径(位置校验推挤用)
	enemyHeight      = 1.8
	headshotY        = 1.55 // 命中点 y 高于此为爆头,伤害 x2
	enemyPatrol      = 1.6  // m/s
	enemyChase       = 3.4  // m/s
	enemySight       = 35.0 // 发现玩家距离
	enemyShootRng    = 22.0 // 停下射击距离
	enemyRespawn     = 20 * time.Second
	playerRespawn    = 5 * time.Second
	crateReset       = 60 * time.Second
	extractRadius    = 4.0
	lootRadius       = 4.0
	maxPlayers       = 32                             // 单房间人数上限
	initialSandboxes = 2                              // 初始沙盒数(常驻不回收)
	maxSandboxes     = 8                              // 沙盒上限(内存约束,单进程)
	sandboxCapacity  = 32                             // 单沙盒总人数上限(4 房间合计)
	maxTotalPlayers  = maxSandboxes * sandboxCapacity // 全服总人数上限(达上限 join 回 busy)
	serverRegion     = "新加坡"                          // 部署区域(welcome.region)
	tickInterval     = 100 * time.Millisecond         // 10Hz 模拟 + snapshot 广播

	// v3 协议与模式
	protocolVersion  = 3
	modeExtraction   = "extraction"
	modeTeam5v5      = "team5v5"
	modeSurvival     = "survival"
	modeBattleRoyale = "battleroyale"

	teamSize       = 5  // team5v5 每队人数(蓝队玩家不足由 AI 补满)
	targetScore    = 20 // team5v5 先到此分胜利
	aiRespawnTeam  = 5 * time.Second
	survivalBaseHP = 80 // 第 N 波敌人血量 = survivalBaseHP + 20*N

	// 体力/饱食(服务端权威,0-100)
	staminaMax         = 100.0
	staminaSprintDrain = 12.0 // 冲刺每秒消耗
	staminaJumpCost    = 8.0  // 每次跳跃消耗
	staminaRegen       = 18.0 // 停冲 1 秒后每秒回复
	staminaRegenDelay  = 1 * time.Second
	sprintSpeedThresh  = 5.5 // state 速度 > 此值推断冲刺(无 sprint 字段时)
	exhaustedMaxSpeed  = 5.0 // 体力耗尽位置校验限速 m/s
	hungerMax          = 100.0
	hungerDecaySec     = 20.0 // 每 20 秒饱食 -1(冲刺额外同速叠加)
	hungerSlowBelow    = 20.0 // 饱食低于此值减速(slow 提示字段)
	hungerSlowMaxSpeed = 4.2  // 饥饿减速位置校验限速 m/s
	starveDamage       = 2    // 饱食为 0 时每 2 秒扣血
	starveInterval     = 2.0
	foodEatRadius      = 3.0 // eat 距离校验 <3m(等于 3 放行)
	foodRespawn        = 60 * time.Second

	// 大逃杀 battleroyale
	brTotalPlayers  = 12               // 真人+AI 填充至 12 参战者
	brInitialRadius = 85.0             // 毒圈初始半径,中心 (0,0)
	brShrinkEvery   = 45 * time.Second // 每 45 秒收缩一圈
	brShrinkFactor  = 0.62             // 每圈半径 x0.62
	brMinRadius     = 6.0              // 毒圈最小半径
	brResetDelay    = 15 * time.Second // 结算后自动开新局延迟
)

// allModes 全部模式(每沙盒一组房间)。
var allModes = []string{modeExtraction, modeTeam5v5, modeSurvival, modeBattleRoyale}

// adminPasswordHash 管理员密码的 SHA-256 哈希(十六进制小写),明文不入代码、
// 不入日志。环境变量 ADMIN_PASSWORD_HASH 可覆盖(测试注入临时哈希用)。
// 联机无密码,此哈希仅用于 /api/admin/login。
const adminPasswordHash = "f211bdadf5971810db35cf8219cb82c41e3061785c77bbd7db382896b2cee8a7"

// checkAdminPassword 校验管理员密码:SHA-256(password) 十六进制小写与期望哈希比对。
func checkAdminPassword(password string) bool {
	expected := strings.ToLower(strings.TrimSpace(os.Getenv("ADMIN_PASSWORD_HASH")))
	if expected == "" {
		expected = adminPasswordHash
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
	case modeBattleRoyale:
		return modeBattleRoyale, true
	}
	return "", false
}

// building 建筑矩形(x1,z1)-(x2,z2)。敌人/出生点/物资箱不放进内部,
// 敌人移动与玩家位置做圆 vs AABB 碰撞,不能穿墙。
type building struct {
	name   string
	x1, z1 float64
	x2, z2 float64
}

// mapDef 一张地图的静态布局:建筑、敌人出生点、物资箱、撤离点。
// 撤离点三图统一南侧 (0,44)(均在建筑外),客户端按图建场景时一致。
type mapDef struct {
	id             string
	name           string // 中文名(管理页/status 展示)
	buildings      []building
	enemySpawns    [][2]float64
	cratePositions [][2]float64
	foodPositions  [][2]float64 // 食物刷新点(每图 8 个,建筑外)
	extractX       float64
	extractZ       float64
}

// inside 点是否在该图任一建筑矩形内(pad 为外扩边距)。
func (m *mapDef) inside(x, z, pad float64) bool {
	for _, b := range m.buildings {
		if x > b.x1-pad && x < b.x2+pad && z > b.z1-pad && z < b.z2+pad {
			return true
		}
	}
	return false
}

const (
	mapWarehouse = "warehouse"
	mapPort      = "port"
	mapMountain  = "mountain"
	mapCity      = "city"
	mapDesert    = "desert"
	mapSnow      = "snow"
	mapJungle    = "jungle"
)

// allMaps 全部地图 id(7 图)。
var allMaps = []string{mapWarehouse, mapPort, mapMountain, mapCity, mapDesert, mapSnow, mapJungle}

// foodKinds 食物种类与补充饱食值:bread 30 / water 20 / can 50。
var foodKinds = []string{"bread", "water", "can", "bread", "can", "water", "bread", "can"}

var foodValues = map[string]float64{"bread": 30, "water": 20, "can": 50}

// mapDefs 七张地图。warehouse 为原有工业仓储布局;port/mountain 建筑
// AABB 按 v3 共享契约,city/desert/snow/jungle 按 v3.3 共享契约,
// 出生点/物资箱/食物点均在建筑外(测试逐点校验),撤离点统一 (0,44)。
var mapDefs = map[string]*mapDef{
	mapWarehouse: {
		id: mapWarehouse, name: "工业仓储",
		buildings: []building{
			{"仓库A", -40, -35, -16, -15},
			{"仓库B", 14, -38, 42, -18},
			{"厂房", -12, -8, 16, 10},
			{"办公楼", 28, 8, 48, 28},
			{"小屋", -48, 12, -32, 26},
		},
		enemySpawns: [][2]float64{
			{-50, -40}, {-28, -42}, {-5, -30}, {5, -42},
			{28, -45}, {50, -30}, {-52, -5}, {-22, -5},
			{22, -2}, {52, 2}, {-20, 20}, {-5, -18},
		},
		cratePositions: [][2]float64{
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
		},
		foodPositions: [][2]float64{
			{-52, -25}, {-8, -42}, {52, -28}, {-24, 2},
			{22, 2}, {-52, 32}, {2, 20}, {52, 18},
		},
		extractX: 0, extractZ: 44,
	},
	mapPort: {
		id: mapPort, name: "港口码头",
		buildings: []building{
			{"集装箱区A", -40, -30, -24, -18},
			{"仓库棚B", -12, -32, 4, -20},
			{"集装箱区C", 16, -30, 34, -16},
			{"码头仓库D", -44, -6, -28, 6},
			{"海关楼E", -8, -8, 10, 4},
			{"集装箱区F", 22, -4, 40, 10},
			{"仓库棚G", -36, 18, -18, 30},
			{"调度楼H", -4, 16, 14, 28},
			{"集装箱区I", 26, 20, 44, 34},
		},
		enemySpawns: [][2]float64{
			{-50, -40}, {-18, -42}, {10, -42}, {44, -40},
			{-50, -16}, {-18, -14}, {12, -12}, {48, -12},
			{-50, 14}, {-14, 12}, {18, 14}, {50, 16},
		},
		cratePositions: [][2]float64{
			{-42, -24}, {-22, -24}, {6, -26}, {36, -23}, {-26, 0},
			{12, -2}, {20, 3}, {-16, 24}, {16, 22}, {24, 27},
		},
		foodPositions: [][2]float64{
			{-52, -24}, {-4, -42}, {44, -23}, {-20, 0},
			{16, 0}, {-45, 24}, {5, 36}, {52, 27},
		},
		extractX: 0, extractZ: 44,
	},
	mapMountain: {
		id: mapMountain, name: "山地哨所",
		buildings: []building{
			{"哨塔区A", -38, -28, -22, -14},
			{"营房B", -6, -30, 8, -18},
			{"弹药库C", 24, -26, 38, -12},
			{"哨所D", -42, -2, -26, 10},
			{"指挥所E", -2, -6, 12, 6},
			{"营房F", 28, 2, 42, 14},
			{"哨塔区G", -30, 20, -14, 32},
			{"营房H", 6, 18, 22, 30},
		},
		enemySpawns: [][2]float64{
			{-50, -40}, {-14, -42}, {16, -42}, {48, -38},
			{-50, -14}, {-14, -12}, {18, -10}, {50, -6},
			{-50, 16}, {-18, 14}, {24, 16}, {50, 24},
		},
		cratePositions: [][2]float64{
			{-40, -21}, {-20, -21}, {-8, -24}, {10, -24}, {22, -19},
			{40, -19}, {-24, 4}, {14, 0}, {26, 8}, {-12, 26},
		},
		foodPositions: [][2]float64{
			{-52, -21}, {1, -42}, {45, -19}, {-19, 4},
			{20, 4}, {-45, 26}, {0, 37}, {50, 8},
		},
		extractX: 0, extractZ: 44,
	},
	mapCity: {
		id: mapCity, name: "城市街区",
		buildings: []building{
			{"写字楼A", -42, -34, -26, -18},
			{"商场B", -16, -36, 0, -20},
			{"酒店C", 10, -34, 28, -18},
			{"公寓D", 36, -32, 50, -16},
			{"银行E", -44, -8, -28, 6},
			{"地铁站F", -14, -6, 4, 8},
			{"医院G", 16, -4, 34, 10},
			{"学校H", -38, 16, -20, 30},
			{"市政厅I", -6, 18, 12, 32},
			{"体育馆J", 24, 18, 44, 32},
		},
		enemySpawns: [][2]float64{
			{-52, -42}, {-21, -42}, {5, -42}, {33, -42},
			{54, -24}, {-52, -1}, {-21, -13}, {10, -12},
			{42, 14}, {-52, 22}, {-13, 12}, {18, 38},
		},
		cratePositions: [][2]float64{
			{-45, -26}, {-21, -26}, {-8, -17}, {32, -26}, {-24, 0},
			{12, 2}, {0, 14}, {-46, 22}, {16, 24}, {48, 24},
		},
		foodPositions: [][2]float64{
			{-52, -26}, {-8, -42}, {54, -6}, {-21, 12},
			{38, -12}, {-46, 36}, {16, 38}, {54, 24},
		},
		extractX: 0, extractZ: 44,
	},
	mapDesert: {
		id: mapDesert, name: "沙漠油田",
		buildings: []building{
			{"油罐区A", -40, -30, -22, -16},
			{"炼油厂B", -8, -34, 10, -20},
			{"油罐区C", 24, -30, 42, -14},
			{"泵站D", -46, -4, -30, 8},
			{"办公营地E", -14, -8, 6, 6},
			{"仓库F", 20, -2, 40, 12},
			{"宿舍G", -34, 18, -16, 30},
			{"维修车间H", 2, 16, 22, 30},
		},
		enemySpawns: [][2]float64{
			{-52, -40}, {-15, -42}, {16, -42}, {48, -38},
			{-52, -12}, {-21, -12}, {14, -12}, {48, 4},
			{-52, 20}, {-8, 12}, {28, 38}, {52, 24},
		},
		cratePositions: [][2]float64{
			{-43, -23}, {-19, -23}, {13, -27}, {45, -22}, {-27, 2},
			{9, 0}, {0, -13}, {-37, 12}, {25, 15}, {-8, 24},
		},
		foodPositions: [][2]float64{
			{-52, -23}, {0, -42}, {52, -22}, {-21, -2},
			{14, 8}, {-46, 24}, {12, 36}, {46, 18},
		},
		extractX: 0, extractZ: 44,
	},
	mapSnow: {
		id: mapSnow, name: "雪原基地",
		buildings: []building{
			{"机库A", -38, -32, -20, -18},
			{"指挥部B", -6, -30, 12, -16},
			{"油料库C", 26, -34, 44, -20},
			{"营房D", -44, -6, -26, 6},
			{"雷达站E", -12, -8, 8, 6},
			{"车库F", 22, -4, 42, 10},
			{"宿舍G", -32, 18, -14, 32},
			{"医疗站H", 4, 16, 24, 30},
		},
		enemySpawns: [][2]float64{
			{-52, -40}, {-13, -42}, {19, -42}, {52, -40},
			{-52, -14}, {-19, -12}, {15, -11}, {50, 2},
			{-52, 18}, {-5, 12}, {31, 38}, {52, 20},
		},
		cratePositions: [][2]float64{
			{-41, -25}, {-17, -25}, {15, -23}, {47, -27}, {-23, 0},
			{11, 0}, {0, -13}, {-35, 12}, {28, 14}, {-7, 24},
		},
		foodPositions: [][2]float64{
			{-52, -25}, {2, -42}, {52, -12}, {-19, 12},
			{15, 8}, {-39, 24}, {14, 37}, {49, 24},
		},
		extractX: 0, extractZ: 44,
	},
	mapJungle: {
		id: mapJungle, name: "丛林村落",
		buildings: []building{
			{"村屋A", -40, -28, -24, -14},
			{"祠堂B", -12, -32, 4, -18},
			{"仓库C", 18, -28, 36, -12},
			{"村屋D", -46, -2, -30, 10},
			{"诊所E", -16, -6, 2, 8},
			{"学校F", 16, 0, 34, 14},
			{"村屋G", -36, 20, -18, 34},
			{"集市H", -2, 18, 16, 32},
			{"哨塔区I", 28, 22, 46, 36},
		},
		enemySpawns: [][2]float64{
			{-52, -38}, {-18, -42}, {11, -42}, {44, -38},
			{-52, -12}, {-21, -10}, {9, -10}, {44, 6},
			{-52, 26}, {-9, 14}, {22, 40}, {52, 28},
		},
		cratePositions: [][2]float64{
			{-43, -21}, {-21, -21}, {7, -25}, {39, -20}, {-27, 4},
			{9, 4}, {-4, -12}, {-39, 14}, {23, 17}, {-9, 26},
		},
		foodPositions: [][2]float64{
			{-52, -21}, {-4, -42}, {52, -20}, {-23, 4},
			{9, 11}, {-44, 27}, {21, 27}, {52, 8},
		},
		extractX: 0, extractZ: 44,
	},
}

// normalizeMap 地图 id 是否合法;空字符串按缺省 warehouse 处理(兼容旧客户端)。
func normalizeMap(m string) (string, bool) {
	switch strings.TrimSpace(m) {
	case "", mapWarehouse:
		return mapWarehouse, true
	case mapPort:
		return mapPort, true
	case mapMountain:
		return mapMountain, true
	case mapCity:
		return mapCity, true
	case mapDesert:
		return mapDesert, true
	case mapSnow:
		return mapSnow, true
	case mapJungle:
		return mapJungle, true
	}
	return "", false
}

// resolveCircle 把圆心 (x,z)、半径 r 的圆推出所有建筑 AABB(贴墙滑动的
// 基础):与建筑重叠时沿最近点方向推到边缘;圆心深入内部时推到最近的边外。
// 只推到刚好不重叠,不额外弹飞。迭代两轮处理相邻建筑夹角。
func resolveCircle(m *mapDef, x, z, r float64) (float64, float64) {
	for iter := 0; iter < 3; iter++ {
		moved := false
		for _, b := range m.buildings {
			cx := clamp(x, b.x1, b.x2)
			cz := clamp(z, b.z1, b.z2)
			dx, dz := x-cx, z-cz
			d2 := dx*dx + dz*dz
			if d2 >= r*r {
				continue
			}
			moved = true
			if d2 > 1e-12 {
				d := math.Sqrt(d2)
				x, z = cx+dx/d*r, cz+dz/d*r
			} else {
				// 圆心在建筑内部(含边界):推到最近的边外 r 处
				left, right := x-b.x1, b.x2-x
				top, bottom := z-b.z1, b.z2-z
				switch min4(left, right, top, bottom) {
				case left:
					x = b.x1 - r
				case right:
					x = b.x2 + r
				case top:
					z = b.z1 - r
				default:
					z = b.z2 + r
				}
			}
		}
		if !moved {
			break
		}
	}
	return clamp(x, mapMinX+r, mapMaxX-r), clamp(z, mapMinZ+r, mapMaxZ-r)
}

func min4(a, b, c, d float64) float64 {
	m := a
	if b < m {
		m = b
	}
	if c < m {
		m = c
	}
	if d < m {
		m = d
	}
	return m
}

var lootItems = []string{"医疗包", "弹药箱", "防弹插板", "金条", "电子元件", "军用口粮"}

// ---------------------------------------------------------------------------
// 游戏状态
// ---------------------------------------------------------------------------

type Player struct {
	ID        int
	Name      string
	Team      string // team5v5 时为 "blue",其余模式为空
	Party     string // 组队开局时的队伍码,快速匹配为空
	X, Y, Z   float64
	Yaw       float64
	Pitch     float64
	HP        int
	Alive     bool
	Extracted bool
	Kills     int // 本局击杀敌人数(管理页展示)
	Deaths    int // 本局死亡次数
	Coins     int // 本局搜刮金币累计
	RespawnAt time.Time
	conn      *Conn
	ready     bool // welcome 已入队后才接收广播,保证 welcome 是第一条消息

	// 体力/饱食(服务端权威)
	Stamina      float64
	Hunger       float64
	sprinting    bool      // 最近一次 state 判定为冲刺
	airborne     bool      // 跳跃边沿检测(防空中重复扣体力)
	regenAt      time.Time // 体力开始回复时刻(停冲+1s)
	lastStateAt  time.Time
	prevX, prevZ float64 // 上一 state 位置(速度推断/限速钳制)
	starveAcc    float64 // 饱食为 0 的扣血计时
	zoneAcc      float64 // 毒圈扣血计时

	// 大逃杀
	Armor     int // 护甲(0-50,百分比减伤,物资箱获得)
	WeaponLv  int // 武器等级(1 起,物资箱升级,伤害加成)
	Placement int // 淘汰名次(0=未淘汰/未结算)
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
	zoneAcc   float64 // 大逃杀毒圈扣血计时
}

type Crate struct {
	ID     int
	X, Z   float64
	Opened bool
}

// Food 食物刷新点:bread/water/can,拾取补充饱食,60 秒后刷新。
type Food struct {
	ID        int
	X, Z      float64
	Kind      string
	Available bool
	RespawnAt time.Time
}

// brZone 大逃杀毒圈:当前圈 + 下一圈(提前下发供客户端画圈)。
type brZone struct {
	X, Z       float64
	R          float64
	NextX      float64
	NextZ      float64
	NextR      float64
	Phase      int // 已收缩次数
	DPS        float64
	ShrinkAt   time.Time
	Ended      bool
	ResetAt    time.Time
	Winner     string
	WinnerTeam string
}

// Game 一个模式房间的完整世界。三个模式各一个 Game,互不干扰。
type Game struct {
	mu           sync.Mutex
	mode         string
	sandboxName  string  // 所属沙盒名(如"沙盒-1",snapshot/welcome 下发)
	mapID        string  // 房间当前地图(空房间由首个加入者定图)
	def          *mapDef // mapID 对应的静态布局
	tick         int64
	tickMs       float64 // 本房间 tick 耗时 EMA(ms,沙盒压力评分用)
	players      map[int]*Player
	enemies      []*Enemy
	crates       []*Crate
	foods        []*Food
	zone         *brZone // 大逃杀毒圈(其他模式为 nil)
	nextID       int
	nextEnemyID  int
	startedAt    time.Time
	cratesResetA time.Time // 全部开启后重置时刻,零值=未排期

	// team5v5
	scoreBlue int
	scoreRed  int
	// survival
	wave int

	// onEvent 管理页事件日志回调(Server 注入;nil 时不记录)
	onEvent func(room, kind, text string)
	// lastTickAt 最近一次 tick 时刻(看门狗停滞检测)
	lastTickAt time.Time
}

func newGame(mode string) *Game {
	g := &Game{
		mode:        mode,
		sandboxName: "沙盒-1",
		mapID:       mapWarehouse,
		def:         mapDefs[mapWarehouse],
		players:     make(map[int]*Player),
		nextID:      1,
		startedAt:   time.Now(),
		lastTickAt:  time.Now(),
	}
	g.rebuildWorldLocked()
	return g
}

// buildCratesFoodsLocked 按当前地图重建物资箱与食物刷新点。须持有 g.mu 或初始化期。
func (g *Game) buildCratesFoodsLocked() {
	g.crates = nil
	for i, cp := range g.def.cratePositions {
		g.crates = append(g.crates, &Crate{ID: i, X: cp[0], Z: cp[1]})
	}
	g.resetFoodsLocked()
}

// resetFoodsLocked 按当前地图重建食物刷新点(全部可拾取)。须持有 g.mu 或初始化期。
func (g *Game) resetFoodsLocked() {
	g.foods = nil
	for i, fp := range g.def.foodPositions {
		kind := foodKinds[i%len(foodKinds)]
		g.foods = append(g.foods, &Food{
			ID: i, X: fp[0], Z: fp[1], Kind: kind, Available: true,
		})
	}
}

// rebuildWorldLocked 按当前地图重建世界:敌人/物资箱/食物位置避开该图建筑。
// team5v5 重建 AI 阵容,survival 回到第 1 波,extraction 12 敌人+10 物资箱,
// battleroyale 重置毒圈+物资箱+AI 填充至 12 参战者。须持有 g.mu 或初始化期。
func (g *Game) rebuildWorldLocked() {
	g.cratesResetA = time.Time{}
	switch g.mode {
	case modeTeam5v5:
		g.enemies = nil
		g.crates = nil
		g.resetFoodsLocked()
		g.ensureTeamAILocked() // 无玩家时蓝红各 5 个 AI 先打着,玩家进来替换蓝队 AI
	case modeSurvival:
		g.crates = nil
		g.resetFoodsLocked()
		g.spawnWaveLocked(1)
	case modeBattleRoyale:
		g.buildCratesFoodsLocked()
		g.resetZoneLocked(time.Now())
		g.enemies = nil
		g.ensureBRLocked()
	default: // extraction
		g.enemies = nil
		for i, sp := range g.def.enemySpawns {
			x, z := resolveCircle(g.def, sp[0], sp[1], enemyRadius)
			e := &Enemy{
				ID: i, SpawnX: x, SpawnZ: z, X: x, Z: z,
				HP: enemyMaxHP, MaxHP: enemyMaxHP, Alive: true, State: "patrol",
				ShootCD: 0.5 + rand.Float64()*0.7,
			}
			g.pickWaypoint(e)
			g.enemies = append(g.enemies, e)
		}
		g.nextEnemyID = len(g.def.enemySpawns)
		g.buildCratesFoodsLocked()
	}
}

// resetZoneLocked 大逃杀毒圈回到初始:中心 (0,0) r=85,预告下一圈。须持有 g.mu 或初始化期。
func (g *Game) resetZoneLocked(now time.Time) {
	g.zone = &brZone{
		X: 0, Z: 0, R: brInitialRadius, Phase: 0, DPS: 2,
		ShrinkAt: now.Add(brShrinkEvery),
	}
	g.planNextZoneLocked()
}

// planNextZoneLocked 计算下一圈:半径 x0.62,中心在当前圈内随机偏移
// (偏移量保证下一圈仍在当前圈内)。须持有 g.mu 或初始化期。
func (g *Game) planNextZoneLocked() {
	z := g.zone
	z.NextR = math.Max(z.R*brShrinkFactor, brMinRadius)
	maxOff := math.Max(z.R-z.NextR, 0) * 0.7
	ang := rand.Float64() * 2 * math.Pi
	off := rand.Float64() * maxOff
	z.NextX = clamp(z.X+math.Cos(ang)*off, mapMinX, mapMaxX)
	z.NextZ = clamp(z.Z+math.Sin(ang)*off, mapMinZ, mapMaxZ)
}

// brSpawn 大逃杀环形出生点(12 个槽位绕地图外围,经碰撞推挤保证建筑外)。
func (g *Game) brSpawn(slot int) (float64, float64) {
	ang := float64(slot%brTotalPlayers) / brTotalPlayers * 2 * math.Pi
	x := math.Cos(ang) * 48
	z := math.Sin(ang) * 40
	return resolveCircle(g.def, x, z, playerRadius)
}

// ensureBRLocked 大逃杀 AI 填充:真人+AI 总参战者 = 12。玩家加入时
// 顶替一个 AI(优先移除已死亡的);新局/重置时补满。须持有 g.mu 或初始化期。
func (g *Game) ensureBRLocked() {
	wantAI := brTotalPlayers - len(g.players)
	if wantAI < 0 {
		wantAI = 0
	}
	for len(g.enemies) > wantAI {
		idx := -1
		for i, e := range g.enemies {
			if !e.Alive {
				idx = i
				break
			}
		}
		if idx < 0 {
			idx = len(g.enemies) - 1
		}
		g.enemies = append(g.enemies[:idx], g.enemies[idx+1:]...)
	}
	for len(g.enemies) < wantAI {
		slot := len(g.players) + len(g.enemies)
		x, z := g.brSpawn(slot)
		e := &Enemy{
			ID: g.nextEnemyID, Team: "red",
			Name:   fmt.Sprintf("AI-%d", g.nextEnemyID+1),
			SpawnX: x, SpawnZ: z, X: x, Z: z,
			HP: enemyMaxHP, MaxHP: enemyMaxHP, Alive: true, State: "patrol",
			ShootCD: 0.5 + rand.Float64()*0.7,
		}
		g.nextEnemyID++
		g.pickWaypoint(e)
		g.enemies = append(g.enemies, e)
	}
}

// brTeamKey 大逃杀队伍标识:组队同 party 为一队,单人自成一队。
func brTeamKey(p *Player) string {
	if p.Party != "" {
		return "party:" + p.Party
	}
	return fmt.Sprintf("solo:%d", p.ID)
}

// brAliveLocked 大逃杀存活参战者数(真人+AI)与存活队伍数。须持有 g.mu。
func (g *Game) brAliveLocked() (aliveCount, aliveTeams int) {
	teams := make(map[string]bool)
	for _, p := range g.players {
		if p.Alive {
			aliveCount++
			teams[brTeamKey(p)] = true
		}
	}
	for _, e := range g.enemies {
		if e.Alive {
			aliveCount++
			teams[fmt.Sprintf("ai:%d", e.ID)] = true
		}
	}
	return aliveCount, len(teams)
}

// checkBREndLocked 大逃杀结算判定:只剩 1 队(或全灭)且有真人参战时
// 广播 br_end{winner,placement},排期自动开新局。须持有 g.mu。
func (g *Game) checkBREndLocked(now time.Time) []map[string]any {
	if g.mode != modeBattleRoyale || g.zone == nil || g.zone.Ended || len(g.players) == 0 {
		return nil
	}
	aliveCount, aliveTeams := g.brAliveLocked()
	if aliveTeams > 1 {
		return nil
	}
	g.zone.Ended = true
	g.zone.ResetAt = now.Add(brResetDelay)
	winner, winnerTeam := "", ""
	for _, p := range g.players {
		if p.Alive {
			winner, winnerTeam = p.Name, brTeamKey(p)
			p.Placement = 1
		}
	}
	if winner == "" {
		for _, e := range g.enemies {
			if e.Alive {
				winner, winnerTeam = e.Name, fmt.Sprintf("ai:%d", e.ID)
				break
			}
		}
	}
	g.zone.Winner, g.zone.WinnerTeam = winner, winnerTeam
	return []map[string]any{event("br_end", map[string]any{
		"winner": winner, "winner_team": winnerTeam,
		"placement": 1, "alive_count": aliveCount,
	})}
}

// resetBRLocked 大逃杀开新局:毒圈/物资/食物重置,AI 重新填充,现有
// 玩家环形出生点满状态复活并广播 respawn。须持有 g.mu。
func (g *Game) resetBRLocked(now time.Time) []map[string]any {
	g.buildCratesFoodsLocked()
	g.resetZoneLocked(now)
	g.enemies = nil
	g.ensureBRLocked()
	var events []map[string]any
	ids := make([]int, 0, len(g.players))
	for id := range g.players {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	partyBase := make(map[string][2]float64)
	for slot, id := range ids {
		p := g.players[id]
		x, z := g.brSpawn(slot)
		if p.Party != "" {
			if base, ok := partyBase[p.Party]; ok {
				x, z = resolveCircle(g.def, base[0]+float64(slot)*1.6, base[1], playerRadius)
			} else {
				partyBase[p.Party] = [2]float64{x, z}
			}
		}
		p.X, p.Z, p.Y = x, z, eyeHeight
		p.prevX, p.prevZ = x, z
		p.HP, p.Alive, p.Extracted = playerMaxHP, true, false
		p.Stamina, p.Hunger = staminaMax, hungerMax
		p.Armor, p.WeaponLv, p.Placement = 0, 1, 0
		p.RespawnAt = time.Time{}
		events = append(events, event("respawn", map[string]any{
			"player": p.ID,
			"spawn":  [3]float64{round2(p.X), eyeHeight, round2(p.Z)},
		}))
	}
	events = append(events, event("br_start", map[string]any{
		"alive_count": brTotalPlayers,
	}))
	return events
}

// setMapLocked 切换房间地图并按新图重置世界(空房间首个加入者定图时调用)。
// 须持有 g.mu。
func (g *Game) setMapLocked(mapID string) {
	g.mapID = mapID
	g.def = mapDefs[mapID]
	g.rebuildWorldLocked()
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
		x, z = resolveCircle(g.def, x, z, enemyRadius)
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
		sp := g.def.enemySpawns[i%len(g.def.enemySpawns)]
		x := clamp(sp[0]+(rand.Float64()*6-3), mapMinX+1, mapMaxX-1)
		z := clamp(sp[1]+(rand.Float64()*6-3), mapMinZ+1, mapMaxZ-1)
		x, z = resolveCircle(g.def, x, z, enemyRadius)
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

// resetRoomLocked 房间无人时新玩家进来先重置对局状态,避免接手残局。
// extraction 按当前地图重建敌人/物资箱;team5v5 清比分回出生点;
// survival 回第 1 波。须持有 g.mu。
func (g *Game) resetRoomLocked() {
	switch g.mode {
	case modeTeam5v5:
		g.scoreBlue, g.scoreRed = 0, 0
		g.resetFoodsLocked()
		g.resetTeamPositionsLocked()
	case modeSurvival:
		g.resetFoodsLocked()
		g.spawnWaveLocked(1)
	case modeBattleRoyale:
		g.resetBRLocked(time.Now())
	default:
		g.rebuildWorldLocked()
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
		p.X, p.Z = resolveCircle(g.def, p.X, p.Z, playerRadius)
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
		e.SpawnX, e.SpawnZ = resolveCircle(g.def, e.SpawnX, e.SpawnZ, enemyRadius)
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

// randomSpawn 该图南侧出生区随机点(撤离点以北,经碰撞推挤保证建筑外)。
func randomSpawn(m *mapDef) (float64, float64) {
	x, z := -12+rand.Float64()*24, 34+rand.Float64()*4
	return resolveCircle(m, x, z, playerRadius)
}

func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		switch r {
		case '<', '>', '&', '"', '\'', '`', '\\':
			return -1
		}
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
// 重要事件(加入/离开/击杀/阵亡/搜刮/撤离/波次/比赛结束)同时记入管理页日志。
func (g *Game) broadcastEvent(ev map[string]any, excludeID int) {
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	g.mu.Lock()
	conns := g.connsLocked(excludeID)
	kind, _ := ev["kind"].(string)
	text := g.describeEventLocked(kind, ev)
	cb := g.onEvent
	g.mu.Unlock()
	if cb != nil && text != "" {
		cb(g.mode, kind, text)
	}
	sendToConns(conns, data)
}

// describeEventLocked 把事件翻成管理页日志一句话;不记录的事件返回空串。须持有 g.mu。
func (g *Game) describeEventLocked(kind string, ev map[string]any) string {
	nameOf := func(key string) string {
		if n, ok := ev[key].(string); ok && n != "" {
			return n
		}
		if id, ok := ev[key].(int); ok {
			if p, exists := g.players[id]; exists {
				return p.Name
			}
			return fmt.Sprintf("玩家%d", id)
		}
		return "玩家"
	}
	switch kind {
	case "join":
		return nameOf("name") + " 加入了房间"
	case "leave":
		return nameOf("name") + " 离开了房间"
	case "enemy_dead":
		if by, ok := ev["by"].(int); ok && by != 0 {
			return nameOf("by") + " 击杀了一名敌人"
		}
		return "一名敌人被击杀"
	case "player_dead":
		return nameOf("player") + " 阵亡"
	case "loot":
		return fmt.Sprintf("%s 搜刮了物资箱(+%v 金币,%v)", nameOf("by"), ev["coins"], ev["item"])
	case "extracted":
		return nameOf("player") + " 成功撤离"
	case "wave":
		return fmt.Sprintf("生存波次推进到第 %v 波", ev["wave"])
	case "match_end":
		return fmt.Sprintf("团队竞技比赛结束,比分 %v : %v", ev["score_blue"], ev["score_red"])
	case "br_end":
		return fmt.Sprintf("大逃杀结束,胜者 %v", ev["winner"])
	case "eat":
		return fmt.Sprintf("%s 吃了食物(%v)", nameOf("player"), ev["kind"])
	}
	return ""
}

func event(kind string, fields map[string]any) map[string]any {
	ev := map[string]any{"t": "event", "kind": kind}
	for k, v := range fields {
		ev[k] = v
	}
	return ev
}

// addPlayer 注册玩家(缺省地图,内部测试用)。满员返回 nil。
func (g *Game) addPlayer(name string, c *Conn) *Player {
	return g.addPlayerMap(name, c, mapWarehouse)
}

// addPlayerMap 注册玩家并处理选图:房间为空时请求的合法地图成为房间地图
// 并按该图重置世界;房间有人时忽略请求、用房间现有地图(调用方从
// welcome.map 告知客户端)。满员返回 nil。welcome 由调用方入队后置 ready。
func (g *Game) addPlayerMap(name string, c *Conn, reqMap string) *Player {
	return g.addPlayerParty(name, c, reqMap, "")
}

// addPlayerParty 同 addPlayerMap,另带组队队伍码:同队成员出生点相邻
// (搜打撤/生存靠首名队友落点,5V5 同为蓝队相邻槽位),快照带 party 标识。
func (g *Game) addPlayerParty(name string, c *Conn, reqMap, party string) *Player {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.players) >= maxPlayers {
		return nil
	}
	if len(g.players) == 0 {
		// 空房间新开局:首个加入者定图(同图也重置,不接手上一局残局)
		if reqMap != g.mapID {
			g.setMapLocked(reqMap) // 已按新图重建世界
			g.scoreBlue, g.scoreRed = 0, 0
		} else {
			g.resetRoomLocked()
		}
	}
	if name == "" {
		name = fmt.Sprintf("玩家%d", g.nextID)
	}
	x, z := randomSpawn(g.def)
	team := ""
	if g.mode == modeTeam5v5 {
		team = "blue"
		x, z = teamSpawn("blue", len(g.players))
		x, z = resolveCircle(g.def, x, z, playerRadius)
	} else if g.mode == modeBattleRoyale && party == "" {
		x, z = g.brSpawn(len(g.players)) // 大逃杀环形出生,单人分散
	} else if party != "" {
		// 组队同出生点组:靠已入场的首名队友落点横向排开
		slot := 0
		for _, other := range g.players {
			if other.Party == party {
				if slot == 0 {
					x, z = other.X, other.Z
				}
				slot++
			}
		}
		if slot > 0 {
			x, z = resolveCircle(g.def, x+float64(slot)*1.6, z, playerRadius)
		} else if g.mode == modeBattleRoyale {
			x, z = g.brSpawn(len(g.players)) // 组队首人环形出生,队友靠拢
		}
	}
	p := &Player{
		ID: g.nextID, Name: name, Team: team, Party: party,
		X: x, Y: eyeHeight, Z: z,
		HP: playerMaxHP, Alive: true,
		Stamina: staminaMax, Hunger: hungerMax, WeaponLv: 1,
		prevX: x, prevZ: z,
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
	if g.mode == modeBattleRoyale {
		g.ensureBRLocked() // 玩家顶替一个 AI,总参战者保持 12
	}
	log.Printf("玩家加入: %s (id=%d, mode=%s, map=%s), 当前房间在线 %d", p.Name, p.ID, g.mode, g.mapID, len(g.players))
	return p
}

func (g *Game) removePlayer(id int) {
	g.mu.Lock()
	p, ok := g.players[id]
	var endEvents []map[string]any
	if ok {
		delete(g.players, id)
		if g.mode == modeTeam5v5 {
			g.ensureTeamAILocked() // 玩家离开,蓝队 AI 补回
		}
		if g.mode == modeBattleRoyale {
			// 离开视为淘汰:可能只剩一队,触发结算(不补 AI)
			endEvents = g.checkBREndLocked(time.Now())
		}
		log.Printf("玩家离开: %s (id=%d, mode=%s), 当前房间在线 %d", p.Name, id, g.mode, len(g.players))
	}
	g.mu.Unlock()
	if ok {
		g.broadcastEvent(event("leave", map[string]any{"player": id, "name": p.Name}), 0)
		for _, ev := range endEvents {
			g.broadcastEvent(ev, 0)
		}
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

// handleState 位置以客户端为准,钳制在地图范围内并做当前地图建筑碰撞:
// 新位置深入建筑内部时推回边缘(防穿墙作弊);只推到刚好贴墙,正常延迟下
// 的轻微压墙只产生小幅修正,不会把正常玩家弹飞。hp 以服务端为准,忽略。
// 死亡/已撤离期间忽略位置更新,防止尸体移动、撤离后漂移。
// 体力/饱食:state 带 sprint 字段以字段为准,否则速度 >5.5m/s 推断冲刺;
// 跳跃(jump 字段或 y 抬升边沿)扣 8 体力;体力耗尽/饱食<20 时位置
// 校验限速钳制(按距上一 state 的时间算最大位移)。
func (g *Game) handleState(id int, m *clientMsg) {
	g.handleStateAt(id, m, time.Now())
}

func (g *Game) handleStateAt(id int, m *clientMsg, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p, ok := g.players[id]
	if !ok || !p.Alive {
		return
	}
	x := clamp(m.X, mapMinX, mapMaxX)
	z := clamp(m.Z, mapMinZ, mapMaxZ)
	x, z = resolveCircle(g.def, x, z, playerRadius)

	dt := now.Sub(p.lastStateAt).Seconds()
	speed := 0.0
	if !p.lastStateAt.IsZero() && dt > 0.01 && dt < 2 {
		speed = distXZ(p.prevX, p.prevZ, x, z) / dt
	}
	// 冲刺判定:sprint 字段优先,否则按速度推断
	if m.Sprint != nil {
		p.sprinting = *m.Sprint && speed > 1
	} else {
		p.sprinting = speed > sprintSpeedThresh
	}
	if p.Stamina <= 0 {
		p.sprinting = false // 体力耗尽不能冲刺
	}
	// 限速钳制:体力耗尽或饥饿减速时,位移不得超过限速 x 时间(+容差)
	maxSpeed := 0.0
	if p.Stamina <= 0 {
		maxSpeed = exhaustedMaxSpeed
	}
	if p.Hunger < hungerSlowBelow {
		maxSpeed = hungerSlowMaxSpeed
	}
	if maxSpeed > 0 && !p.lastStateAt.IsZero() && dt > 0.01 && dt < 2 {
		allowed := maxSpeed*dt + 0.6
		if d := distXZ(p.prevX, p.prevZ, x, z); d > allowed {
			ratio := allowed / d
			x = p.prevX + (x-p.prevX)*ratio
			z = p.prevZ + (z-p.prevZ)*ratio
			x, z = resolveCircle(g.def, x, z, playerRadius)
		}
	}
	// 跳跃扣体力:jump 字段边沿或 y 明显抬升(眼高 1.7,跳起 >2.05)
	jumping := m.Y > eyeHeight+0.35 || (m.Jump != nil && *m.Jump)
	if jumping && !p.airborne {
		p.Stamina = clamp(p.Stamina-staminaJumpCost, 0, staminaMax)
		p.regenAt = now.Add(staminaRegenDelay)
	}
	p.airborne = jumping

	p.X, p.Z = x, z
	p.prevX, p.prevZ = x, z
	p.lastStateAt = now
	p.Y = clamp(m.Y, 0, 10)
	p.Yaw = m.Yaw
	p.Pitch = clamp(m.Pitch, -1.55, 1.55)
}

// updateVitalsLocked 推进一名玩家的体力/饱食 dt 秒,返回待广播事件
// (饥饿扣血/死亡)。须持有 g.mu。
func (g *Game) updateVitalsLocked(p *Player, dt float64, now time.Time) []map[string]any {
	if !p.Alive || dt <= 0 {
		return nil
	}
	sprinting := p.sprinting && now.Sub(p.lastStateAt) < 600*time.Millisecond
	if sprinting && p.Stamina > 0 {
		p.Stamina = clamp(p.Stamina-staminaSprintDrain*dt, 0, staminaMax)
		p.regenAt = now.Add(staminaRegenDelay) // 停冲 1 秒后才回复
	} else if !now.Before(p.regenAt) {
		p.Stamina = clamp(p.Stamina+staminaRegen*dt, 0, staminaMax)
	}
	// 饱食:每 20 秒 -1,冲刺额外同速叠加(即冲刺时双倍消耗)
	decay := dt / hungerDecaySec
	if sprinting {
		decay *= 2
	}
	p.Hunger = clamp(p.Hunger-decay, 0, hungerMax)
	if p.Hunger > 0 {
		p.starveAcc = 0
		return nil
	}
	p.starveAcc += dt
	var events []map[string]any
	for p.starveAcc >= starveInterval && p.Alive {
		p.starveAcc -= starveInterval
		events = append(events, g.damagePlayerLocked(p, starveDamage, "", now)...)
	}
	return events
}

// handleEat 吃食物:存活、食物可拾取、距离 <3m 才生效;补充饱食
// (bread 30/water 20/can 50),60 秒后刷新,snapshot foods 同步消失。
func (g *Game) handleEat(id, foodID int) {
	g.handleEatAt(id, foodID, time.Now())
}

func (g *Game) handleEatAt(id, foodID int, now time.Time) {
	g.mu.Lock()
	p, ok := g.players[id]
	if !ok || !p.Alive || foodID < 0 || foodID >= len(g.foods) {
		g.mu.Unlock()
		return
	}
	f := g.foods[foodID]
	if !f.Available || distXZ(p.X, p.Z, f.X, f.Z) > foodEatRadius {
		g.mu.Unlock()
		return
	}
	f.Available = false
	f.RespawnAt = now.Add(foodRespawn)
	p.Hunger = clamp(p.Hunger+foodValues[f.Kind], 0, hungerMax)
	hunger := int(math.Round(p.Hunger))
	kind := f.Kind
	g.mu.Unlock()

	g.broadcastEvent(event("eat", map[string]any{
		"player": id, "food_id": foodID, "kind": kind, "hunger": hunger,
	}), 0)
}

// rayHitEnemy 射线与敌人竖直圆柱(半径 0.5、高 1.8)的求交。
// 返回命中距离 t 与命中点 y。方向须已归一化。
func rayHitEnemy(ox, oy, oz, dx, dy, dz float64, e *Enemy) (float64, float64, bool) {
	return rayHitCylinder(ox, oy, oz, dx, dy, dz, e.X, e.Z)
}

// rayHitCylinder 射线与竖直圆柱(圆心 cx,cz,半径 0.5、高 1.8)求交,
// 敌人与大逃杀真人玩家共用。方向须已归一化。
func rayHitCylinder(ox, oy, oz, dx, dy, dz, cx, cz float64) (float64, float64, bool) {
	const maxRange = 160.0
	best := math.Inf(1)

	// 侧面:xz 平面射线-圆求交
	fx, fz := ox-cx, oz-cz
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
			hx, hz := ox+dx*t-cx, oz+dz*t-cz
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
	if by != 0 {
		if killer, ok := g.players[by]; ok {
			killer.Kills++
		}
	}
	events := []map[string]any{
		event("hit", map[string]any{"enemy": e.ID, "hp": 0, "by": by, "team": e.Team}),
		event("enemy_dead", map[string]any{"enemy": e.ID, "by": by, "team": e.Team}),
	}
	switch g.mode {
	case modeBattleRoyale:
		e.RespawnAt = time.Time{} // 大逃杀淘汰不复活
		events = append(events, g.checkBREndLocked(now)...)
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
// 玩家死亡 5s 后复活(survival 的 player_dead 带 wave 作为结算信息);
// 大逃杀死亡不复活,带 placement/spectate 观战提示并判定结算。
func (g *Game) damagePlayerLocked(p *Player, dmg int, byTeam string, now time.Time) []map[string]any {
	return g.damagePlayerByLocked(p, dmg, byTeam, 0, false, now)
}

// damagePlayerByLocked 同 damagePlayerLocked,另带击杀者玩家 id(by,
// 大逃杀击杀计数)与护甲减伤标记(armored:大逃杀枪击伤害按护甲
// 百分比减伤,毒圈/饥饿伤害不减)。须持有 g.mu。
func (g *Game) damagePlayerByLocked(p *Player, dmg int, byTeam string, by int, armored bool, now time.Time) []map[string]any {
	if !p.Alive {
		return nil
	}
	if armored && p.Armor > 0 {
		dmg = int(math.Round(float64(dmg) * float64(100-p.Armor) / 100))
		if dmg < 1 {
			dmg = 1
		}
	}
	p.HP -= dmg
	if p.HP > 0 {
		return []map[string]any{event("player_hit", map[string]any{
			"player": p.ID, "hp": p.HP, "dmg": dmg, "by": by,
		})}
	}
	p.HP = 0
	p.Alive = false
	p.Deaths++
	if by != 0 && by != p.ID {
		if killer, ok := g.players[by]; ok {
			killer.Kills++
		}
	}
	dead := map[string]any{"player": p.ID, "by": by}
	if g.mode == modeSurvival {
		dead["wave"] = g.wave
	}
	if g.mode == modeBattleRoyale {
		p.RespawnAt = time.Time{} // 淘汰观战,不复活
		// 本队是否全灭:全灭则定名次 = 存活队伍数+1
		teamAlive := false
		for _, o := range g.players {
			if o.Alive && brTeamKey(o) == brTeamKey(p) {
				teamAlive = true
				break
			}
		}
		if !teamAlive {
			_, aliveTeams := g.brAliveLocked()
			p.Placement = aliveTeams + 1
			for _, o := range g.players {
				if brTeamKey(o) == brTeamKey(p) && o.Placement == 0 {
					o.Placement = p.Placement
				}
			}
		}
		dead["placement"] = p.Placement
		dead["spectate"] = true
		aliveCount, _ := g.brAliveLocked()
		dead["alive_count"] = aliveCount
	} else {
		p.RespawnAt = now.Add(playerRespawn)
	}
	events := []map[string]any{
		event("player_hit", map[string]any{"player": p.ID, "hp": 0, "dmg": dmg, "by": by}),
		event("player_dead", dead),
	}
	if g.mode == modeBattleRoyale {
		if p.Placement > 0 {
			events = append(events, event("br_eliminated", map[string]any{
				"player": p.ID, "name": p.Name, "placement": p.Placement,
			}))
		}
		events = append(events, g.checkBREndLocked(now)...)
	}
	if g.mode == modeTeam5v5 && byTeam == "red" {
		g.scoreRed++
		events = append(events, g.scoreEventLocked())
		events = append(events, g.checkMatchEndLocked()...)
	}
	return events
}

// handleShoot 服务端射线判定:广播 shot,命中最近的存活敌人则扣血并广播 hit,
// 爆头(y>1.55)伤害 x2。team5v5 只命中红队 AI(无友军伤害),击杀计分;
// battleroyale 额外可命中真人玩家(同队免伤,护甲减伤,武器等级加成),
// 其他模式玩家互射不生效。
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

	if g.mode == modeBattleRoyale && p.WeaponLv > 1 {
		dmg *= 1 + 0.25*float64(p.WeaponLv-1) // 物资箱武器升级加成
	}
	var hitEnemy *Enemy
	var hitPlayer *Player
	hitT, hitY := math.Inf(1), 0.0
	for _, e := range g.enemies {
		if !e.Alive {
			continue
		}
		if g.mode == modeTeam5v5 && e.Team != "red" {
			continue // 无友军伤害:蓝队 AI 不可被玩家命中
		}
		if t, y, hit := rayHitEnemy(ox, oy, oz, dx, dy, dz, e); hit && t < hitT {
			hitEnemy, hitPlayer, hitT, hitY = e, nil, t, y
		}
	}
	if g.mode == modeBattleRoyale {
		// 真人互射:命中其他玩家(组队同队免伤),取最近者
		for _, o := range g.players {
			if !o.Alive || o.ID == id {
				continue
			}
			if p.Party != "" && o.Party == p.Party {
				continue // 同队免伤
			}
			if t, y, hit := rayHitCylinder(ox, oy, oz, dx, dy, dz, o.X, o.Z); hit && t < hitT {
				hitEnemy, hitPlayer, hitT, hitY = nil, o, t, y
			}
		}
	}
	if hitEnemy != nil || hitPlayer != nil {
		amount := dmg
		if hitY > headshotY {
			amount *= 2
		}
		if hitEnemy != nil {
			events = append(events, g.damageEnemyLocked(
				hitEnemy, int(math.Round(amount)), id, p.Team, time.Now())...)
		} else {
			events = append(events, g.damagePlayerByLocked(
				hitPlayer, int(math.Round(amount)), p.Team, id, true, time.Now())...)
		}
	}
	g.mu.Unlock()

	for _, ev := range events {
		g.broadcastEvent(ev, 0)
	}
}

// handleLoot 距离 <=4m 且未开启则开启:搜打撤随机金币 60-300 + 随机
// 物品;大逃杀随机武器升级/护甲/食物(loot 事件带 weapon_lv/armor/
// hunger)。全部开启后 60s 重置(大逃杀不重置,新局重置)。
func (g *Game) handleLoot(id int, crateID int) {
	g.mu.Lock()
	p, ok := g.players[id]
	if (g.mode != modeExtraction && g.mode != modeBattleRoyale) || !ok || !p.Alive || crateID < 0 || crateID >= len(g.crates) {
		g.mu.Unlock()
		return
	}
	c := g.crates[crateID]
	if c.Opened || distXZ(p.X, p.Z, c.X, c.Z) > lootRadius {
		g.mu.Unlock()
		return
	}
	c.Opened = true
	coins := 0
	item := ""
	extra := map[string]any{}
	if g.mode == modeBattleRoyale {
		switch rand.Intn(3) {
		case 0:
			if p.WeaponLv < 3 {
				p.WeaponLv++
			}
			item = fmt.Sprintf("武器升级 Lv%d", p.WeaponLv)
		case 1:
			p.Armor = int(clamp(float64(p.Armor+15), 0, 50))
			item = "护甲 +15"
		default:
			p.Hunger = clamp(p.Hunger+40, 0, hungerMax)
			item = "军用口粮"
		}
		extra["weapon_lv"] = p.WeaponLv
		extra["armor"] = p.Armor
		extra["hunger"] = int(math.Round(p.Hunger))
	} else {
		coins = 60 + rand.Intn(241)
		p.Coins += coins
		item = lootItems[rand.Intn(len(lootItems))]
	}
	allOpened := true
	for _, other := range g.crates {
		if !other.Opened {
			allOpened = false
			break
		}
	}
	if allOpened && g.mode == modeExtraction {
		g.cratesResetA = time.Now().Add(crateReset)
	}
	g.mu.Unlock()

	ev := event("loot", map[string]any{
		"crate": crateID, "by": id, "coins": coins, "item": item,
	})
	for k, v := range extra {
		ev[k] = v
	}
	g.broadcastEvent(ev, 0)
}

// handleExtract 在撤离点半径内且存活:广播 extracted,标记已撤离,5s 后重生。
func (g *Game) handleExtract(id int) {
	g.mu.Lock()
	p, ok := g.players[id]
	if g.mode != modeExtraction || !ok || !p.Alive || distXZ(p.X, p.Z, g.def.extractX, g.def.extractZ) > extractRadius {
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
		if !g.def.inside(x, z, 1) {
			e.WaypointX, e.WaypointZ, e.HasWP = x, z, true
			return
		}
	}
	e.WaypointX, e.WaypointZ, e.HasWP = e.SpawnX, e.SpawnZ, true
}

// moveEnemy 朝目标移动一步,做当前地图建筑 AABB 碰撞(圆 vs AABB):
// 先沿 x、再沿 z 分轴移动并推挤,斜向撞墙时沿墙滑动;正对墙面被完全挡住
// 时沿墙面切向绕行(方向取目标所在一侧,目标正对时按敌人 id 定向,避免
// 抖动),不穿墙、不卡死。返回是否产生了有效移动(巡逻被挡时换路点)。
func (g *Game) moveEnemy(e *Enemy, tx, tz, speed, dt float64) bool {
	// 起点先推出建筑(出生/复活/地图切换后的保险)
	e.X, e.Z = resolveCircle(g.def, e.X, e.Z, enemyRadius)
	dx, dz := tx-e.X, tz-e.Z
	d := math.Hypot(dx, dz)
	if d < 1e-6 {
		return true
	}
	step := math.Min(speed*dt, d)
	ux, uz := dx/d, dz/d
	startX, startZ := e.X, e.Z
	// 分轴移动 + 推挤 = 贴墙滑动
	e.X, e.Z = resolveCircle(g.def, e.X+ux*step, e.Z, enemyRadius)
	e.X, e.Z = resolveCircle(g.def, e.X, e.Z+uz*step, enemyRadius)
	moved := distXZ(startX, startZ, e.X, e.Z)
	if moved < step*0.35 && d > step {
		// 正对墙面基本没动:沿切向绕行
		px, pz := -uz, ux // 期望方向的垂直方向
		sign := 1.0
		if dot := (tx-e.X)*px + (tz-e.Z)*pz; dot < 0 {
			sign = -1
		} else if dot == 0 && e.ID%2 == 1 {
			sign = -1
		}
		nx, nz := resolveCircle(g.def, e.X+px*sign*step, e.Z+pz*sign*step, enemyRadius)
		if distXZ(e.X, e.Z, nx, nz) > step*0.3 {
			e.X, e.Z = nx, nz
			moved = distXZ(startX, startZ, e.X, e.Z)
		}
	}
	if moved < 1e-4 {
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
//   - battleroyale:仇恨优先,否则 35m 内最近对手(真人或其他 AI)。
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

	if g.mode == modeBattleRoyale {
		// 大逃杀 AI:仇恨优先,否则 35m 内最近的对手(真人或其他 AI)
		if e.AggroID != 0 && now.Before(e.AggroTill) {
			if p, ok := g.players[e.AggroID]; ok && p.Alive {
				return &combatTarget{player: p, x: p.X, z: p.Z}, distXZ(e.X, e.Z, p.X, p.Z)
			}
		}
		e.AggroID = 0
		var best *combatTarget
		bestDist := math.Inf(1)
		for _, p := range g.players {
			if p.Alive {
				if d := distXZ(e.X, e.Z, p.X, p.Z); d < bestDist && d < enemySight {
					best, bestDist = &combatTarget{player: p, x: p.X, z: p.Z}, d
				}
			}
		}
		for _, o := range g.enemies {
			if o.Alive && o.ID != e.ID {
				if d := distXZ(e.X, e.Z, o.X, o.Z); d < bestDist && d < enemySight {
					best, bestDist = &combatTarget{enemy: o, x: o.X, z: o.Z}, d
				}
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
	g.lastTickAt = now
	var events []map[string]any

	// 物资箱全部开启后 60s 重置(extraction)
	if !g.cratesResetA.IsZero() && !now.Before(g.cratesResetA) {
		for _, c := range g.crates {
			c.Opened = false
		}
		g.cratesResetA = time.Time{}
	}

	// 食物刷新:拾取后 60s 恢复可拾取
	for _, f := range g.foods {
		if !f.Available && !f.RespawnAt.IsZero() && !now.Before(f.RespawnAt) {
			f.Available = true
			f.RespawnAt = time.Time{}
		}
	}

	// 体力/饱食推进(服务端权威)
	for _, p := range g.players {
		events = append(events, g.updateVitalsLocked(p, dt, now)...)
	}

	// 大逃杀:结算后自动开新局;毒圈收缩与圈外扣血
	if g.mode == modeBattleRoyale && g.zone != nil {
		if g.zone.Ended {
			if len(g.players) > 0 && !now.Before(g.zone.ResetAt) {
				events = append(events, g.resetBRLocked(now)...)
			}
		} else {
			events = append(events, g.stepZoneLocked(dt, now)...)
		}
	}

	// 玩家复活(死亡/撤离 5s 后,出生区满血;team5v5 回蓝队出生点)
	for _, p := range g.players {
		if !p.Alive && !p.RespawnAt.IsZero() && !now.Before(p.RespawnAt) {
			if g.mode == modeTeam5v5 {
				p.X, p.Z = teamSpawn("blue", p.ID)
				p.X, p.Z = resolveCircle(g.def, p.X, p.Z, playerRadius)
			} else {
				p.X, p.Z = randomSpawn(g.def)
			}
			p.Y = eyeHeight
			p.HP = playerMaxHP
			p.Alive = true
			p.Extracted = false
			p.Stamina, p.Hunger = staminaMax, hungerMax
			p.prevX, p.prevZ = p.X, p.Z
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
			if g.mode != modeSurvival && g.mode != modeBattleRoyale && !e.RespawnAt.IsZero() && !now.Before(e.RespawnAt) {
				e.X, e.Z = resolveCircle(g.def, e.SpawnX, e.SpawnZ, enemyRadius)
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
						events = append(events, g.damagePlayerByLocked(target.player, dmg, e.Team, 0, g.mode == modeBattleRoyale, now)...)
					} else if target.enemy != nil {
						events = append(events, g.damageEnemyLocked(target.enemy, dmg, 0, e.Team, now)...)
					}
				}
			}
		case target != nil:
			e.State = "chase"
			e.ShootCD = math.Max(e.ShootCD-dt, 0.3) // 进入射程后别立刻开火
			g.moveEnemy(e, target.x, target.z, enemyChase, dt)
		default:
			e.State = "patrol"
			if !e.HasWP || distXZ(e.X, e.Z, e.WaypointX, e.WaypointZ) < 1 {
				g.pickWaypoint(e)
			}
			if !g.moveEnemy(e, e.WaypointX, e.WaypointZ, enemyPatrol, dt) {
				g.pickWaypoint(e) // 被建筑挡住,换路点绕行
			}
		}
	}
	return events
}

// stepZoneLocked 大逃杀毒圈推进:到时收缩到下一圈(phase+1,圈外
// 每秒扣血递增),圈外真人/AI 每秒扣 DPS 点血。须持有 g.mu。
func (g *Game) stepZoneLocked(dt float64, now time.Time) []map[string]any {
	z := g.zone
	var events []map[string]any
	if !now.Before(z.ShrinkAt) && z.R > brMinRadius {
		z.X, z.Z, z.R = z.NextX, z.NextZ, z.NextR
		z.Phase++
		z.DPS = 2 + float64(z.Phase)*2 // 圈外扣血递增:4,6,8...
		z.ShrinkAt = now.Add(brShrinkEvery)
		g.planNextZoneLocked()
		aliveCount, _ := g.brAliveLocked()
		events = append(events, event("zone_shrink", map[string]any{
			"x": round2(z.X), "z": round2(z.Z), "r": round2(z.R),
			"next_x": round2(z.NextX), "next_z": round2(z.NextZ), "next_r": round2(z.NextR),
			"phase": z.Phase, "dps": z.DPS, "alive_count": aliveCount,
		}))
	}
	// 圈外扣血:每累计 1 秒扣 DPS(护甲不减)
	for _, p := range g.players {
		if !p.Alive {
			continue
		}
		if distXZ(p.X, p.Z, z.X, z.Z) > z.R {
			p.zoneAcc += dt
			for p.zoneAcc >= 1 && p.Alive {
				p.zoneAcc -= 1
				events = append(events, g.damagePlayerLocked(p, int(z.DPS), "", now)...)
			}
		} else {
			p.zoneAcc = 0
		}
	}
	for _, e := range g.enemies {
		if !e.Alive {
			continue
		}
		if distXZ(e.X, e.Z, z.X, z.Z) > z.R {
			e.zoneAcc += dt
			for e.zoneAcc >= 1 && e.Alive {
				e.zoneAcc -= 1
				events = append(events, g.damageEnemyLocked(e, int(z.DPS), 0, "", now)...)
			}
		} else {
			e.zoneAcc = 0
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
	Team      string  `json:"team,omitempty"`  // team5v5: "blue"
	Party     string  `json:"party,omitempty"` // 组队队伍码,同队标识
	X         float64 `json:"x"`
	Y         float64 `json:"y"`
	Z         float64 `json:"z"`
	Yaw       float64 `json:"yaw"`
	Pitch     float64 `json:"pitch"`
	HP        int     `json:"hp"`
	Alive     bool    `json:"alive"`
	Extracted bool    `json:"extracted"`
	Stamina   int     `json:"stamina"`        // 体力 0-100
	Hunger    int     `json:"hunger"`         // 饱食 0-100
	Slow      bool    `json:"slow,omitempty"` // 饱食<20 减速提示
	Kills     int     `json:"kills"`
	Armor     int     `json:"armor,omitempty"`     // 大逃杀护甲
	WeaponLv  int     `json:"weapon_lv,omitempty"` // 大逃杀武器等级
	Placement int     `json:"placement,omitempty"` // 大逃杀淘汰名次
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

type snapshotFood struct {
	ID   int     `json:"id"`
	X    float64 `json:"x"`
	Z    float64 `json:"z"`
	Kind string  `json:"kind"` // bread|water|can
}

// snapshotZone 大逃杀毒圈(battleroyale 专用,其他模式 omitempty 不出现)。
type snapshotZone struct {
	X          float64 `json:"x"`
	Z          float64 `json:"z"`
	R          float64 `json:"r"`
	NextX      float64 `json:"next_x"`
	NextZ      float64 `json:"next_z"`
	NextR      float64 `json:"next_r"`
	Phase      int     `json:"phase"`
	AliveCount int     `json:"alive_count"`
}

type snapshotMsg struct {
	T            string `json:"t"`
	Mode         string `json:"mode"`
	Map          string `json:"map"`     // 房间实际地图 id
	Sandbox      string `json:"sandbox"` // 所属沙盒名,如"沙盒-1"
	Tick         int64  `json:"tick"`
	PlayersCount int    `json:"players_count"`
	// team5v5 模式状态(指针+omitempty:0 分也照常输出,其他模式不出现)
	ScoreBlue   *int `json:"score_blue,omitempty"`
	ScoreRed    *int `json:"score_red,omitempty"`
	TargetScore *int `json:"target_score,omitempty"`
	// survival 模式状态
	Wave        *int `json:"wave,omitempty"`
	EnemiesLeft *int `json:"enemies_left,omitempty"`

	Zone *snapshotZone `json:"zone,omitempty"` // battleroyale 毒圈

	Players []snapshotPlayer `json:"players"`
	Enemies []snapshotEnemy  `json:"enemies"`
	Crates  []snapshotCrate  `json:"crates"`
	Foods   []snapshotFood   `json:"foods"` // 当前可拾取食物
}

// snapshotLocked 构建当前房间 snapshot。须持有 g.mu。
func (g *Game) snapshotLocked() snapshotMsg {
	msg := snapshotMsg{
		T:            "snapshot",
		Mode:         g.mode,
		Map:          g.mapID,
		Sandbox:      g.sandboxName,
		Tick:         g.tick,
		PlayersCount: len(g.players),
		Players:      make([]snapshotPlayer, 0, len(g.players)),
		Enemies:      make([]snapshotEnemy, 0, len(g.enemies)),
		Crates:       make([]snapshotCrate, 0, len(g.crates)),
		Foods:        make([]snapshotFood, 0, len(g.foods)),
	}
	if g.mode == modeBattleRoyale && g.zone != nil {
		aliveCount, _ := g.brAliveLocked()
		msg.Zone = &snapshotZone{
			X: round2(g.zone.X), Z: round2(g.zone.Z), R: round2(g.zone.R),
			NextX: round2(g.zone.NextX), NextZ: round2(g.zone.NextZ), NextR: round2(g.zone.NextR),
			Phase: g.zone.Phase, AliveCount: aliveCount,
		}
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
			ID: p.ID, Name: p.Name, Team: p.Team, Party: p.Party,
			X: round2(p.X), Y: round2(p.Y), Z: round2(p.Z),
			Yaw: round2(p.Yaw), Pitch: round2(p.Pitch),
			HP: p.HP, Alive: p.Alive, Extracted: p.Extracted,
			Stamina:   int(math.Round(clamp(p.Stamina, 0, staminaMax))),
			Hunger:    int(math.Round(clamp(p.Hunger, 0, hungerMax))),
			Slow:      p.Hunger < hungerSlowBelow,
			Kills:     p.Kills,
			Armor:     p.Armor,
			WeaponLv:  p.WeaponLv,
			Placement: p.Placement,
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
	for _, f := range g.foods {
		if f.Available {
			msg.Foods = append(msg.Foods, snapshotFood{
				ID: f.ID, X: f.X, Z: f.Z, Kind: f.Kind,
			})
		}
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

// Sandbox 一个沙盒:独立一组 4 模式房间(单进程内多沙盒,非多物理机)。
type Sandbox struct {
	ID       int
	Name     string // "沙盒-1" 等
	Rooms    map[string]*Game
	initial  bool // 初始沙盒常驻不回收
	reserved int  // 分配中预留名额(防并发超卖/误回收),sandboxMu 保护
}

// playerCount 沙盒总人数(4 房间合计,不含预留)。
func (sb *Sandbox) playerCount() int {
	n := 0
	for _, g := range sb.Rooms {
		g.mu.Lock()
		n += len(g.players)
		g.mu.Unlock()
	}
	return n
}

// pressure 沙盒压力分 0-100:人数利用率 60 分 + 房间 tick 耗时 40 分。
func (sb *Sandbox) pressure() float64 {
	players := sb.playerCount()
	tickSum, tickN := 0.0, 0
	for _, g := range sb.Rooms {
		g.mu.Lock()
		tickSum += g.tickMs
		tickN++
		g.mu.Unlock()
	}
	avgTick := 0.0
	if tickN > 0 {
		avgTick = tickSum / float64(tickN)
	}
	score := clamp(float64(players)/sandboxCapacity, 0, 1)*60 +
		clamp(avgTick/40, 0, 1)*40
	return math.Round(clamp(score, 0, 100)*10) / 10
}

type Server struct {
	rooms         map[string]*Game // 兼容别名:沙盒-1 的房间组(mode -> 房间)
	sandboxMu     sync.Mutex
	sandboxes     []*Sandbox
	nextSandboxID int
	webDir        string // 网页版静态目录(含 index.html 时托管)
	startedAt     time.Time
	done          chan struct{}
	once          sync.Once

	// 网页版静态资源内容版本缓存:版本由文件内容哈希决定(见 webAssetVersion),
	// sig 是文件 size+modtime 签名,签名不变时不重复哈希 35MB 的 wasm。
	webVerMu  sync.Mutex
	webVerSig string
	webVer    string

	// 管理页:事件日志环形缓冲(最近 100 条)+ 登录 token(内存,2 小时过期)
	adminMu     sync.Mutex
	eventLog    []adminEvent
	adminTokens map[string]time.Time

	// 压力评分:tick 平均耗时 EMA + 繁忙阈值 + 测试注入钩子
	pressureMu       sync.Mutex
	tickAvgMs        float64
	busyThreshold    float64
	pressureOverride *float64 // 非 nil 时压力分固定为此值(仅测试注入)

	// 滑块验证码:挑战与一次性 token(内存,过期清理)
	captchaMu  sync.Mutex
	challenges map[string]*captchaChallenge
	capTokens  map[string]*captchaToken

	// 安全防护:按 IP 令牌桶限流 + 并发连接上限 + 后台登录失败锁定
	secMu      sync.Mutex
	buckets    map[string]*tokenBucket // key: 类别|IP
	connByIP   map[string]int
	connTotal  int
	loginFails map[string]*loginFailState

	// 联机大厅组队:队伍码 -> 队伍(开局后解散,关系写入 Player.Party)
	partyMu      sync.Mutex
	parties      map[string]*party
	nextMemberID int

	// 内层看门狗:tick 停滞检测 + panic 恢复计数
	wdMu          sync.Mutex
	wdChecks      int64
	wdRecoveries  int64
	wdPanics      int64
	wdLastCheckAt time.Time
	wdLastRecover string
}

// adminEvent 管理页最近事件一条。
type adminEvent struct {
	Time int64  `json:"time"` // Unix 秒
	Room string `json:"room"`
	Kind string `json:"kind"`
	Text string `json:"text"`
}

func newServer() *Server {
	s := &Server{
		nextSandboxID: 1,
		webDir:        "web",
		startedAt:     time.Now(),
		done:          make(chan struct{}),
		adminTokens:   make(map[string]time.Time),
		busyThreshold: defaultBusyThreshold,
		challenges:    make(map[string]*captchaChallenge),
		capTokens:     make(map[string]*captchaToken),
		buckets:       make(map[string]*tokenBucket),
		connByIP:      make(map[string]int),
		loginFails:    make(map[string]*loginFailState),
		parties:       make(map[string]*party),
		nextMemberID:  1,
	}
	if v := strings.TrimSpace(os.Getenv("PRESSURE_BUSY_THRESHOLD")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f > 0 && f <= 100 {
			s.busyThreshold = f
		} else {
			log.Printf("PRESSURE_BUSY_THRESHOLD 无效 (%q),使用缺省 %.0f", v, defaultBusyThreshold)
		}
	}
	// 沙盒池:初始 2 个沙盒常驻,满员自动扩容至上限 8 个
	for i := 0; i < initialSandboxes; i++ {
		s.sandboxes = append(s.sandboxes, s.newSandboxLocked(true))
	}
	s.rooms = s.sandboxes[0].Rooms
	s.recordEvent("", "server", fmt.Sprintf("服务端启动,%d 沙盒就绪(上限 %d,单沙盒 %d 人)", initialSandboxes, maxSandboxes, sandboxCapacity))
	return s
}

// newSandboxLocked 新建沙盒(4 模式房间,snapshot/welcome 带沙盒名)。
// 调用方须持有 sandboxMu 或初始化期。
func (s *Server) newSandboxLocked(initial bool) *Sandbox {
	sb := &Sandbox{
		ID:      s.nextSandboxID,
		Name:    fmt.Sprintf("沙盒-%d", s.nextSandboxID),
		Rooms:   make(map[string]*Game, len(allModes)),
		initial: initial,
	}
	s.nextSandboxID++
	for _, mode := range allModes {
		g := newGame(mode)
		g.sandboxName = sb.Name
		g.onEvent = s.recordEvent
		sb.Rooms[mode] = g
	}
	return sb
}

// sandboxSnapshot 当前沙盒列表快照(不持锁遍历用)。
func (s *Server) sandboxSnapshot() []*Sandbox {
	s.sandboxMu.Lock()
	defer s.sandboxMu.Unlock()
	return append([]*Sandbox(nil), s.sandboxes...)
}

// allRooms 全部沙盒的全部房间(主循环/看门狗/status 遍历)。
func (s *Server) allRooms() []*Game {
	var rooms []*Game
	for _, sb := range s.sandboxSnapshot() {
		for _, mode := range allModes {
			rooms = append(rooms, sb.Rooms[mode])
		}
	}
	return rooms
}

// recycleSandboxesLocked 回收空的非初始沙盒(人数+预留均为 0)。
// 须持有 sandboxMu。
func (s *Server) recycleSandboxesLocked() {
	kept := s.sandboxes[:0]
	for _, sb := range s.sandboxes {
		if !sb.initial && sb.reserved == 0 && sb.playerCount() == 0 {
			log.Printf("沙盒回收: %s(空沙盒)", sb.Name)
			s.recordEvent("", "sandbox", sb.Name+" 空闲回收")
			continue
		}
		kept = append(kept, sb)
	}
	s.sandboxes = kept
}

// canAllocate 是否有沙盒能容纳 need 名玩家进入 mode 房间(含可扩容)。
func (s *Server) canAllocate(mode string, need int) bool {
	s.sandboxMu.Lock()
	defer s.sandboxMu.Unlock()
	s.recycleSandboxesLocked()
	for _, sb := range s.sandboxes {
		if sb.playerCount()+sb.reserved+need <= sandboxCapacity &&
			sb.Rooms[mode].playerCount()+need <= maxPlayers {
			return true
		}
	}
	return len(s.sandboxes) < maxSandboxes && need <= sandboxCapacity
}

// allocateRoom 为 need 名玩家分配沙盒+mode 房间并预留名额,调用方
// 入场后须 releaseReservation。分配规则:同模式已有人的沙盒优先
// (避免把同一局玩家拆散到不同沙盒),其余按负载(人数+压力分)
// 取最闲;现有沙盒全满且未达上限时自动扩新沙盒;无处可去返回 nil。
func (s *Server) allocateRoom(mode string, need int) (*Sandbox, *Game) {
	s.sandboxMu.Lock()
	defer s.sandboxMu.Unlock()
	s.recycleSandboxesLocked()
	var best, bestAffinity *Sandbox
	bestLoad, bestAffinityLoad := math.Inf(1), math.Inf(1)
	for _, sb := range s.sandboxes {
		players := sb.playerCount()
		if players+sb.reserved+need > sandboxCapacity {
			continue
		}
		roomPlayers := sb.Rooms[mode].playerCount()
		if roomPlayers+need > maxPlayers {
			continue
		}
		load := float64(players+sb.reserved) + sb.pressure()*0.1
		if load < bestLoad {
			best, bestLoad = sb, load
		}
		if roomPlayers > 0 && load < bestAffinityLoad {
			bestAffinity, bestAffinityLoad = sb, load
		}
	}
	chosen := bestAffinity
	if chosen == nil {
		chosen = best
	}
	if chosen == nil {
		if len(s.sandboxes) >= maxSandboxes || need > sandboxCapacity {
			return nil, nil
		}
		chosen = s.newSandboxLocked(false)
		s.sandboxes = append(s.sandboxes, chosen)
		log.Printf("沙盒扩容: 新建 %s(当前 %d/%d)", chosen.Name, len(s.sandboxes), maxSandboxes)
		s.recordEvent("", "sandbox", "扩容新建 "+chosen.Name)
	}
	chosen.reserved += need
	return chosen, chosen.Rooms[mode]
}

// releaseReservation 入场完成(或失败)后释放预留名额。
func (s *Server) releaseReservation(sb *Sandbox, need int) {
	if sb == nil {
		return
	}
	s.sandboxMu.Lock()
	sb.reserved -= need
	if sb.reserved < 0 {
		sb.reserved = 0
	}
	s.sandboxMu.Unlock()
}

// recordEvent 记一条管理页事件,只保留最近 100 条。
func (s *Server) recordEvent(room, kind, text string) {
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	s.eventLog = append(s.eventLog, adminEvent{
		Time: time.Now().Unix(), Room: room, Kind: kind, Text: text,
	})
	if len(s.eventLog) > 100 {
		s.eventLog = append([]adminEvent(nil), s.eventLog[len(s.eventLog)-100:]...)
	}
}

// run 10Hz 推进全部沙盒房间的模拟 + snapshot 广播,直到 stop。
// 同时启动内层看门狗 goroutine(每 5 秒检查房间 tick 停滞)。
func (s *Server) run() {
	go s.watchdogLoop()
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
			for _, g := range s.allRooms() {
				s.tickRoom(g, dt, now)
			}
		}
	}
}

// tickRoom 推进一个房间一 tick;panic 被 recover,不拖垮进程/其他房间。
func (s *Server) tickRoom(g *Game, dt float64, now time.Time) {
	tickStart := time.Now()
	defer func() {
		ms := float64(time.Since(tickStart).Microseconds()) / 1000
		g.mu.Lock()
		if g.tickMs == 0 {
			g.tickMs = ms
		} else {
			g.tickMs = g.tickMs*0.9 + ms*0.1
		}
		g.mu.Unlock()
		s.pressureMu.Lock()
		if s.tickAvgMs == 0 {
			s.tickAvgMs = ms
		} else {
			s.tickAvgMs = s.tickAvgMs*0.9 + ms*0.1 // EMA
		}
		s.pressureMu.Unlock()
	}()
	locked := false
	defer func() {
		if r := recover(); r != nil {
			if locked {
				g.mu.Unlock()
			}
			s.notePanic(g.mode, fmt.Sprintf("房间 %s tick panic 已恢复: %v", roomNames[g.mode], r))
		}
	}()
	g.mu.Lock()
	locked = true
	events := g.step(dt, now)
	g.mu.Unlock()
	locked = false
	for _, ev := range events {
		g.broadcastEvent(ev, 0)
	}
	g.broadcastSnapshot()
}

// notePanic 记录一次 panic 恢复:计数 + 事件日志 + 服务器日志。
func (s *Server) notePanic(room, text string) {
	s.wdMu.Lock()
	s.wdPanics++
	s.wdMu.Unlock()
	log.Printf("看门狗: %s", text)
	s.recordEvent(room, "panic", text)
}

// watchdogLoop 内层看门狗:每 5 秒检查各房间 tick 是否停滞 >10 秒。
func (s *Server) watchdogLoop() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.done:
			return
		case now := <-ticker.C:
			s.checkWatchdog(now)
		}
	}
}

// checkWatchdog 一次停滞检查(可单测,遍历全部沙盒):停滞房间重置世界状态并记事件。
// 用 TryLock 避免房间锁被卡死时看门狗自己也挂住。
func (s *Server) checkWatchdog(now time.Time) {
	defer func() {
		if r := recover(); r != nil {
			s.notePanic("", fmt.Sprintf("看门狗检查 panic 已恢复: %v", r))
		}
	}()
	s.wdMu.Lock()
	s.wdChecks++
	s.wdLastCheckAt = now
	s.wdMu.Unlock()
	for _, sb := range s.sandboxSnapshot() {
		for _, mode := range allModes {
			g := sb.Rooms[mode]
			if !g.mu.TryLock() {
				continue // 锁被占用(可能正 tick),下轮再看
			}
			stalled := now.Sub(g.lastTickAt) > 10*time.Second
			if stalled {
				g.recoverRoomLocked()
				g.lastTickAt = now
			}
			g.mu.Unlock()
			if stalled {
				text := fmt.Sprintf("看门狗: %s %s 房间 tick 停滞超过 10 秒,已重置房间世界状态", sb.Name, roomNames[mode])
				s.wdMu.Lock()
				s.wdRecoveries++
				s.wdLastRecover = text
				s.wdMu.Unlock()
				log.Printf("%s", text)
				s.recordEvent(mode, "watchdog", text)
			}
		}
	}
	// 空的非初始沙盒回收
	s.sandboxMu.Lock()
	s.recycleSandboxesLocked()
	s.sandboxMu.Unlock()
}

// recoverRoomLocked 看门狗恢复:重置房间世界(敌人/物资/比分/波次/玩家状态)。须持有 g.mu。
func (g *Game) recoverRoomLocked() {
	g.resetRoomLocked()
	g.resetFoodsLocked()
	if g.mode == modeExtraction {
		for _, e := range g.enemies {
			e.X, e.Z = e.SpawnX, e.SpawnZ
			e.HP, e.Alive, e.State, e.AggroID = e.MaxHP, true, "patrol", 0
			g.pickWaypoint(e)
		}
		for _, c := range g.crates {
			c.Opened = false
		}
		g.cratesResetA = time.Time{}
	}
	for _, p := range g.players {
		p.HP, p.Alive, p.Extracted = playerMaxHP, true, false
		p.RespawnAt = time.Time{}
	}
}

func (s *Server) stop() {
	s.once.Do(func() { close(s.done) })
}

// ---------------------------------------------------------------------------
// 安全防护:CC 限流 / 连接上限 / 后台防爆破 / 安全响应头
// 应用层防护目标是被刷不崩;流量型 DDoS 靠 Altare/Cloudflare 上游清洗。
// 本服务无 SQL/数据库(纯内存),无 SQL 注入面;无命令执行;静态文件防穿越。
// ---------------------------------------------------------------------------

const (
	// 全局/单 IP 并发连接上限(HTTP+WS;WS 连接在 handler 内持有计数)
	maxConcurrentConns   = 512
	maxConcurrentConnsIP = 64
	adminLoginMaxFails   = 5
	adminLoginLockout    = 15 * time.Minute
	wsJoinTimeout        = 30 * time.Second // 未 join 连接超时踢掉(captcha 消息刷新此计时)
	wsCaptchaMaxFrame    = 60000            // WS 滑块挑战单帧上限,超限分两帧发
	wsMsgRatePerSec      = 60.0             // 单连接消息令牌桶补充速率(正常约 10-20/s)
	wsMsgBurst           = 120.0
	wsMaxRateViolations  = 300 // 超频累计过多断开
	wsMaxInvalidMsgs     = 50  // 异常消息累计过多断开
	securityCSP          = "default-src 'self'; script-src 'self' 'unsafe-inline' 'wasm-unsafe-eval'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' data: blob:; font-src 'self' data:; connect-src 'self' ws: wss:; worker-src 'self' blob:; object-src 'none'; base-uri 'self'; frame-ancestors 'none'; form-action 'self'"
)

// tokenBucket 按 IP 令牌桶。
type tokenBucket struct {
	tokens float64
	last   time.Time
}

// loginFailState 后台登录失败计数与锁定截止。
type loginFailState struct {
	fails     int
	lockUntil time.Time
	last      time.Time
}

// clientIP 取客户端 IP:Altare HTTPS 域名在反向代理后,优先
// CF-Connecting-IP / X-Forwarded-For 首项(须为合法 IP),否则 RemoteAddr。
// 直连时伪造 XFF 只能绕过单 IP 配额,全局连接上限与压力 busy 仍兜底。
func clientIP(r *http.Request) string {
	for _, h := range []string{"CF-Connecting-IP", "X-Forwarded-For"} {
		v := r.Header.Get(h)
		if v == "" {
			continue
		}
		first := strings.TrimSpace(strings.Split(v, ",")[0])
		if net.ParseIP(first) != nil {
			return first
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

// allowRate 令牌桶限流:key 类别下该 IP 是否放行。
func (s *Server) allowRate(class, ip string, burst, perSec float64) bool {
	now := time.Now()
	s.secMu.Lock()
	defer s.secMu.Unlock()
	if s.buckets == nil {
		s.buckets = make(map[string]*tokenBucket)
	}
	if len(s.buckets) > 20000 { // 防桶表被海量伪造 IP 撑爆:清闲置桶
		for k, b := range s.buckets {
			if now.Sub(b.last) > 10*time.Minute {
				delete(s.buckets, k)
			}
		}
	}
	key := class + "|" + ip
	b, ok := s.buckets[key]
	if !ok {
		b = &tokenBucket{tokens: burst, last: now}
		s.buckets[key] = b
	}
	b.tokens = math.Min(burst, b.tokens+now.Sub(b.last).Seconds()*perSec)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// acquireConn 并发连接计数;超限返回 false。releaseConn 释放。
func (s *Server) acquireConn(ip string) bool {
	s.secMu.Lock()
	defer s.secMu.Unlock()
	if s.connByIP == nil {
		s.connByIP = make(map[string]int)
	}
	if s.connTotal >= maxConcurrentConns || s.connByIP[ip] >= maxConcurrentConnsIP {
		return false
	}
	s.connTotal++
	s.connByIP[ip]++
	return true
}

func (s *Server) releaseConn(ip string) {
	s.secMu.Lock()
	defer s.secMu.Unlock()
	if s.connTotal > 0 {
		s.connTotal--
	}
	if s.connByIP[ip] <= 1 {
		delete(s.connByIP, ip)
	} else {
		s.connByIP[ip]--
	}
}

// adminLoginLocked 后台登录是否被锁定,返回剩余秒数。
func (s *Server) adminLoginLocked(ip string) (bool, int) {
	s.secMu.Lock()
	defer s.secMu.Unlock()
	st, ok := s.loginFails[ip]
	if !ok || time.Now().After(st.lockUntil) {
		return false, 0
	}
	return true, int(time.Until(st.lockUntil).Seconds()) + 1
}

// noteAdminLoginFail 记一次密码失败,达上限锁定;返回是否刚触发锁定。
func (s *Server) noteAdminLoginFail(ip string) bool {
	s.secMu.Lock()
	defer s.secMu.Unlock()
	if s.loginFails == nil {
		s.loginFails = make(map[string]*loginFailState)
	}
	if len(s.loginFails) > 20000 {
		now := time.Now()
		for k, st := range s.loginFails {
			if now.Sub(st.last) > time.Hour && now.After(st.lockUntil) {
				delete(s.loginFails, k)
			}
		}
	}
	st, ok := s.loginFails[ip]
	if !ok {
		st = &loginFailState{}
		s.loginFails[ip] = st
	}
	st.fails++
	st.last = time.Now()
	if st.fails >= adminLoginMaxFails {
		st.lockUntil = time.Now().Add(adminLoginLockout)
		st.fails = 0
		return true
	}
	return false
}

func (s *Server) clearAdminLoginFails(ip string) {
	s.secMu.Lock()
	defer s.secMu.Unlock()
	delete(s.loginFails, ip)
}

// securityMiddleware 安全响应头 + 按 IP 限流 + 并发连接上限。
// 配额留足余量:网页加载几十请求、后台 2 秒一刷、WS 升级均远低于限额。
func (s *Server) securityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", securityCSP)
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		ip := clientIP(r)
		// 分类限流:验证码(图片渲染贵)与后台登录更严,其余宽松
		class, burst, perSec := "http", 240.0, 40.0
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/captcha"):
			class, burst, perSec = "captcha", 30, 0.5
		case r.URL.Path == "/api/admin/login":
			class, burst, perSec = "adminlogin", 10, 0.1
		}
		if !s.allowRate(class, ip, burst, perSec) {
			h.Set("Retry-After", "5")
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": "请求过于频繁,请稍后再试"})
			return
		}
		if !s.acquireConn(ip) {
			h.Set("Retry-After", "5")
			s.recordEvent("", "security", "并发连接达上限,拒绝新连接")
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "服务器繁忙，请稍后再试"})
			return
		}
		defer s.releaseConn(ip)
		next.ServeHTTP(w, r)
	})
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
	mux.HandleFunc("/admin", func(w http.ResponseWriter, r *http.Request) {
		s.serveAdmin(w, r)
	})
	mux.HandleFunc("/api/status", func(w http.ResponseWriter, r *http.Request) {
		s.handleStatus(w, r)
	})
	mux.HandleFunc("/api/admin/login", func(w http.ResponseWriter, r *http.Request) {
		s.handleAdminLogin(w, r)
	})
	mux.HandleFunc("/api/captcha", func(w http.ResponseWriter, r *http.Request) {
		s.handleCaptcha(w, r)
	})
	mux.HandleFunc("/api/captcha/verify", func(w http.ResponseWriter, r *http.Request) {
		s.handleCaptchaVerify(w, r)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if s.serveWeb(w, r) {
			return // web/ 网页版托管已处理
		}
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		s.serveAdmin(w, r) // 无网页版时根路径就是后端管理 UI
	})
	return s.securityMiddleware(mux)
}

// ---------------------------------------------------------------------------
// 服务器压力评分(0-100)与繁忙拒绝
// ---------------------------------------------------------------------------

// defaultBusyThreshold 压力分达到此值时 join 回 busy 拒绝新玩家。
// 环境变量 PRESSURE_BUSY_THRESHOLD 可覆盖(0<值<=100)。
const defaultBusyThreshold = 85.0

// pressureStatus /api/status 的 pressure 字段。
type pressureStatus struct {
	Score      float64 `json:"score"`      // 0-100 综合分
	Level      string  `json:"level"`      // low|medium|high|critical
	Players    int     `json:"players"`    // 全服在线玩家
	TickMs     float64 `json:"tick_ms"`    // 单房间 tick 平均耗时(EMA)
	Goroutines int     `json:"goroutines"` // 当前 goroutine 数
	MemMB      float64 `json:"mem_mb"`     // 进程堆内存 MB
	Busy       bool    `json:"busy"`       // 分数达阈值或人数达上限
}

// pressureScore 纯函数综合分,各分项归一化加权(总权重 100):
//   - 在线玩家 35 分:总人数 / maxTotalPlayers(8 沙盒 x32=256) 封顶
//   - tick 耗时 30 分:单房间 tick 平均 ms / 40ms 封顶(tick 间隔 100ms,
//     单房间吃掉 40ms 已属重载)
//   - goroutine 15 分:(数量-20 基线)/480 封顶(约 500 个满分)
//   - 内存 20 分:堆内存 MB / 512 封顶
//
// 任一输入增大分数单调不减,结果钳制 0-100。
func pressureScore(players int, tickMs float64, goroutines int, memMB float64) float64 {
	clamp01 := func(v float64) float64 { return clamp(v, 0, 1) }
	score := clamp01(float64(players)/maxTotalPlayers)*35 +
		clamp01(tickMs/40)*30 +
		clamp01(float64(goroutines-20)/480)*15 +
		clamp01(memMB/512)*20
	return clamp(score, 0, 100)
}

func pressureLevel(score float64) string {
	switch {
	case score >= 85:
		return "critical"
	case score >= 65:
		return "high"
	case score >= 40:
		return "medium"
	default:
		return "low"
	}
}

// currentPressure 计算当前压力。totalPlayers 由调用方传入(避免重复锁房间)。
func (s *Server) currentPressure(totalPlayers int) pressureStatus {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	memMB := float64(mem.Alloc) / 1024 / 1024
	goroutines := runtime.NumGoroutine()
	s.pressureMu.Lock()
	tickMs := s.tickAvgMs
	threshold := s.busyThreshold
	override := s.pressureOverride
	s.pressureMu.Unlock()
	score := pressureScore(totalPlayers, tickMs, goroutines, memMB)
	if override != nil {
		score = clamp(*override, 0, 100)
	}
	return pressureStatus{
		Score:      math.Round(score*10) / 10,
		Level:      pressureLevel(score),
		Players:    totalPlayers,
		TickMs:     math.Round(tickMs*100) / 100,
		Goroutines: goroutines,
		MemMB:      math.Round(memMB*10) / 10,
		Busy:       score >= threshold || totalPlayers >= maxTotalPlayers,
	}
}

// setPressureOverride 测试钩子:注入固定压力分(nil 恢复真实计算)。
func (s *Server) setPressureOverride(score *float64) {
	s.pressureMu.Lock()
	s.pressureOverride = score
	s.pressureMu.Unlock()
}

// totalPlayers 全服在线人数(全部沙盒房间求和)。
func (s *Server) totalPlayers() int {
	n := 0
	for _, sb := range s.sandboxSnapshot() {
		n += sb.playerCount()
	}
	return n
}

// playerCount 房间当前人数。
func (g *Game) playerCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.players)
}

// ---------------------------------------------------------------------------
// 滑块验证码:程序化生成背景图+拼图块,服务端校验位置后发一次性 token。
//
// 协议:
//   GET  /api/captcha?purpose=join|admin
//        -> {id, bg_png_b64, piece_png_b64, piece_y, width, height,
//            piece_width, piece_height}
//        piece_y 为拼图块上边缘 / 背景高(0..1);缺口 x 不出现在响应里
//        (仅环境变量 CAPTCHA_TEST_MODE=1 时额外返回 gap_x 供无头集成,
//        部署时切勿设置)。
//   POST /api/captcha/verify {id, x}
//        x 为拼图块左边缘 / 背景宽(0..1),与缺口左边缘归一化坐标比对,
//        容差 ±0.03。成功 -> {ok:true, token};失败 -> {ok:false, error}。
//        挑战 2 分钟过期,失败 3 次作废,成功即作废(重放拒绝);
//        token 一次性、5 分钟过期、绑定 purpose(join/admin 不互通)。
//   WS 通道(v3.3.2,网页 HTTP 不可靠时游戏客户端走此路,仅 join 用途):
//        客户端发 {t:"captcha_request",purpose:"join"}
//          -> {t:"captcha_challenge",id,bg_png_b64,piece_png_b64,...}
//             (超 wsCaptchaMaxFrame 时分 captcha_challenge_bg +
//              captcha_challenge_piece 两帧,客户端拼齐再显示)
//        客户端发 {t:"captcha_verify",captcha_id,x}
//          -> {t:"captcha_result",ok:true,token} / {ok:false,error}
//        WS 校验成功即标记本连接 captchaOK,后续 join/组队不再消费
//        token(token 仍签发,供断线重连回退;join 时若带 token 会烧掉)。
//        未 join 连接可发 captcha 消息,且每条 captcha 消息刷新
//        wsJoinTimeout 计时,保证拖动窗口充足。
// ---------------------------------------------------------------------------

const (
	captchaPurposeJoin  = "join"
	captchaPurposeAdmin = "admin"

	captchaWidth        = 320
	captchaHeight       = 160
	captchaPieceSize    = 48
	captchaTolerance    = 0.03
	captchaChallengeTTL = 2 * time.Minute
	captchaTokenTTL     = 5 * time.Minute
	captchaMaxAttempts  = 3
	captchaMaxStored    = 10000 // 挑战+token 存储上限,防刷爆内存
)

type captchaChallenge struct {
	purpose  string
	gapX     float64 // 缺口左边缘归一化坐标(0..1),不下发客户端
	expires  time.Time
	attempts int
}

type captchaToken struct {
	purpose string
	expires time.Time
}

func randomHex(n int) (string, error) {
	raw := make([]byte, n)
	if _, err := cryptorand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// cleanupCaptchaLocked 清理过期挑战/token。须持有 captchaMu。
func (s *Server) cleanupCaptchaLocked(now time.Time) {
	for id, ch := range s.challenges {
		if now.After(ch.expires) {
			delete(s.challenges, id)
		}
	}
	for tok, t := range s.capTokens {
		if now.After(t.expires) {
			delete(s.capTokens, tok)
		}
	}
}

// inPieceShape 拼图块形状掩码(48x48):圆角方块主体 + 右侧圆形凸钮。
func inPieceShape(x, y int) bool {
	// 右侧凸钮:圆心 (40,24) 半径 7
	if dx, dy := x-40, y-24; dx*dx+dy*dy <= 49 {
		return true
	}
	// 主体:x∈[0,40], y∈[4,44],四角圆角半径 6
	if x < 0 || x > 40 || y < 4 || y > 44 {
		return false
	}
	corners := [][2]int{{6, 10}, {34, 10}, {6, 38}, {34, 38}}
	if (x < 6 || x > 34) && (y < 10 || y > 38) {
		for _, c := range corners {
			if dx, dy := x-c[0], y-c[1]; dx*dx+dy*dy <= 36 {
				return true
			}
		}
		return false
	}
	return true
}

func isPieceEdge(x, y int) bool {
	if !inPieceShape(x, y) {
		return false
	}
	return !inPieceShape(x-1, y) || !inPieceShape(x+1, y) ||
		!inPieceShape(x, y-1) || !inPieceShape(x, y+1)
}

// blendPixel 把颜色 c 以 alpha(0..1) 叠到 img 的 (x,y) 上。
func blendPixel(img *image.RGBA, x, y int, c color.RGBA, alpha float64) {
	if x < 0 || y < 0 || x >= captchaWidth || y >= captchaHeight {
		return
	}
	i := img.PixOffset(x, y)
	for ch := 0; ch < 3; ch++ {
		src := []uint8{c.R, c.G, c.B}[ch]
		img.Pix[i+ch] = uint8(float64(img.Pix[i+ch])*(1-alpha) + float64(src)*alpha)
	}
	img.Pix[i+3] = 255
}

// renderCaptchaImages 程序化生成背景图(纹理图案+缺口暗色轮廓)与拼图块图
// (缺口处原图裁剪,形状外透明)。gapX/gapY 为缺口左上角像素坐标。
func renderCaptchaImages(gapX, gapY int) (bgPNG, piecePNG []byte, err error) {
	// 随机配色:深色渐变底 + 亮色图案,保证缺口/拼图块可辨认
	palettes := [][3]color.RGBA{
		{{24, 42, 84, 255}, {64, 120, 180, 255}, {245, 166, 35, 255}},
		{{18, 64, 52, 255}, {44, 140, 110, 255}, {250, 210, 90, 255}},
		{{64, 28, 72, 255}, {130, 70, 160, 255}, {90, 220, 220, 255}},
		{{84, 36, 24, 255}, {180, 90, 50, 255}, {120, 210, 250, 255}},
		{{30, 34, 48, 255}, {90, 110, 150, 255}, {255, 122, 26, 255}},
	}
	pal := palettes[rand.Intn(len(palettes))]
	bg := image.NewRGBA(image.Rect(0, 0, captchaWidth, captchaHeight))
	for y := 0; y < captchaHeight; y++ {
		for x := 0; x < captchaWidth; x++ {
			t := float64(x+y) / float64(captchaWidth+captchaHeight)
			i := bg.PixOffset(x, y)
			bg.Pix[i] = uint8(float64(pal[0].R)*(1-t) + float64(pal[1].R)*t)
			bg.Pix[i+1] = uint8(float64(pal[0].G)*(1-t) + float64(pal[1].G)*t)
			bg.Pix[i+2] = uint8(float64(pal[0].B)*(1-t) + float64(pal[1].B)*t)
			bg.Pix[i+3] = 255
		}
	}
	// 随机圆/矩形/斜线纹理
	for n := 0; n < 26; n++ {
		c := pal[rand.Intn(3)]
		alpha := 0.18 + rand.Float64()*0.3
		switch rand.Intn(3) {
		case 0: // 圆
			cx, cy, r := rand.Intn(captchaWidth), rand.Intn(captchaHeight), 10+rand.Intn(42)
			for y := cy - r; y <= cy+r; y++ {
				for x := cx - r; x <= cx+r; x++ {
					if (x-cx)*(x-cx)+(y-cy)*(y-cy) <= r*r {
						blendPixel(bg, x, y, c, alpha)
					}
				}
			}
		case 1: // 矩形
			x0, y0 := rand.Intn(captchaWidth-40), rand.Intn(captchaHeight-30)
			w, h := 20+rand.Intn(70), 12+rand.Intn(40)
			for y := y0; y < y0+h; y++ {
				for x := x0; x < x0+w; x++ {
					blendPixel(bg, x, y, c, alpha)
				}
			}
		default: // 斜线
			x0, y0 := rand.Intn(captchaWidth), rand.Intn(captchaHeight)
			dx, dy := rand.Intn(121)-60, rand.Intn(81)-40
			for step := 0; step <= 60; step++ {
				x, y := x0+dx*step/60, y0+dy*step/60
				for oy := -1; oy <= 1; oy++ {
					for ox := -1; ox <= 1; ox++ {
						blendPixel(bg, x+ox, y+oy, c, alpha+0.15)
					}
				}
			}
		}
	}
	for n := 0; n < 1600; n++ { // 噪点
		blendPixel(bg, rand.Intn(captchaWidth), rand.Intn(captchaHeight),
			color.RGBA{255, 255, 255, 255}, rand.Float64()*0.25)
	}

	// 拼图块:裁剪缺口处原图(画缺口之前),形状外透明,描边
	piece := image.NewRGBA(image.Rect(0, 0, captchaPieceSize, captchaPieceSize))
	for y := 0; y < captchaPieceSize; y++ {
		for x := 0; x < captchaPieceSize; x++ {
			if !inPieceShape(x, y) {
				continue
			}
			si := bg.PixOffset(gapX+x, gapY+y)
			di := piece.PixOffset(x, y)
			copy(piece.Pix[di:di+3], bg.Pix[si:si+3])
			piece.Pix[di+3] = 255
			if isPieceEdge(x, y) {
				piece.Pix[di], piece.Pix[di+1], piece.Pix[di+2] = 255, 255, 255
			}
		}
	}
	// 缺口:暗色轮廓 + 白色描边
	for y := 0; y < captchaPieceSize; y++ {
		for x := 0; x < captchaPieceSize; x++ {
			if !inPieceShape(x, y) {
				continue
			}
			i := bg.PixOffset(gapX+x, gapY+y)
			if isPieceEdge(x, y) {
				bg.Pix[i], bg.Pix[i+1], bg.Pix[i+2] = 240, 244, 250
			} else {
				for ch := 0; ch < 3; ch++ {
					bg.Pix[i+ch] = uint8(float64(bg.Pix[i+ch]) * 0.32)
				}
			}
		}
	}
	var bgBuf, pieceBuf bytes.Buffer
	if err := png.Encode(&bgBuf, bg); err != nil {
		return nil, nil, err
	}
	if err := png.Encode(&pieceBuf, piece); err != nil {
		return nil, nil, err
	}
	return bgBuf.Bytes(), pieceBuf.Bytes(), nil
}

// newCaptchaChallenge 创建挑战并返回下发内容。gap_x 仅测试模式下发。
func (s *Server) newCaptchaChallenge(purpose string) (map[string]any, error) {
	gapX := 60 + rand.Intn(captchaWidth-captchaPieceSize-60-16) // 60..250
	gapY := 12 + rand.Intn(captchaHeight-captchaPieceSize-24)   // 12..99
	bgPNG, piecePNG, err := renderCaptchaImages(gapX, gapY)
	if err != nil {
		return nil, err
	}
	id, err := randomHex(16)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	s.captchaMu.Lock()
	s.cleanupCaptchaLocked(now)
	if len(s.challenges)+len(s.capTokens) >= captchaMaxStored {
		s.captchaMu.Unlock()
		return nil, errors.New("captcha store full")
	}
	s.challenges[id] = &captchaChallenge{
		purpose: purpose,
		gapX:    float64(gapX) / captchaWidth,
		expires: now.Add(captchaChallengeTTL),
	}
	s.captchaMu.Unlock()

	resp := map[string]any{
		"ok":            true,
		"id":            id,
		"bg_png_b64":    base64.StdEncoding.EncodeToString(bgPNG),
		"piece_png_b64": base64.StdEncoding.EncodeToString(piecePNG),
		"piece_y":       float64(gapY) / captchaHeight,
		"width":         captchaWidth,
		"height":        captchaHeight,
		"piece_width":   captchaPieceSize,
		"piece_height":  captchaPieceSize,
	}
	if os.Getenv("CAPTCHA_TEST_MODE") == "1" {
		// 仅无头集成测试:部署时切勿设置此环境变量
		resp["gap_x"] = float64(gapX) / captchaWidth
	}
	return resp, nil
}

func (s *Server) handleCaptcha(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	purpose := r.URL.Query().Get("purpose")
	if purpose != captchaPurposeJoin && purpose != captchaPurposeAdmin {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "purpose 须为 join 或 admin"})
		return
	}
	resp, err := s.newCaptchaChallenge(purpose)
	if err != nil {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": "验证码请求过于频繁,请稍后再试"})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// verifyCaptcha 校验滑块位置:成功作废挑战并签发绑定 purpose 的一次性
// token;失败计数,达上限作废;过期/不存在/重放一律失败。
func (s *Server) verifyCaptcha(id string, x float64) (string, bool) {
	now := time.Now()
	s.captchaMu.Lock()
	defer s.captchaMu.Unlock()
	ch, ok := s.challenges[id]
	if !ok {
		return "", false
	}
	if now.After(ch.expires) {
		delete(s.challenges, id)
		return "", false
	}
	if math.Abs(x-ch.gapX) > captchaTolerance {
		ch.attempts++
		if ch.attempts >= captchaMaxAttempts {
			delete(s.challenges, id)
		}
		return "", false
	}
	delete(s.challenges, id) // 一次性:成功即作废,重放拒绝
	tok, err := randomHex(32)
	if err != nil {
		return "", false
	}
	s.capTokens[tok] = &captchaToken{purpose: ch.purpose, expires: now.Add(captchaTokenTTL)}
	return tok, true
}

func (s *Server) handleCaptchaVerify(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	var body struct {
		ID string  `json:"id"`
		X  float64 `json:"x"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil ||
		body.ID == "" || body.X < 0 || body.X > 1 {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "验证码参数错误"})
		return
	}
	tok, ok := s.verifyCaptcha(body.ID, body.X)
	if !ok {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "验证码不正确或已过期,请重试"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token": tok})
}

// consumeCaptchaToken 消费一次性 token:须存在、未过期、purpose 匹配;
// 无论成败,存在的 token 都被删除(防重放/试探)。
func (s *Server) consumeCaptchaToken(tok, purpose string) bool {
	if tok == "" {
		return false
	}
	s.captchaMu.Lock()
	defer s.captchaMu.Unlock()
	t, ok := s.capTokens[tok]
	if !ok {
		return false
	}
	delete(s.capTokens, tok)
	return t.purpose == purpose && !time.Now().After(t.expires)
}

// ---------------------------------------------------------------------------
// 后端管理 UI:/admin 页面 + /api/status + /api/admin/login
// 公开概览不含玩家名单;完整数据(玩家列表/事件日志)需管理员密码+滑块
// 验证码登录换 token。
// 不泄露密码哈希与玩家 IP。UI 内嵌单文件,无外部 CDN/字体/图片。
// ---------------------------------------------------------------------------

var roomNames = map[string]string{
	modeExtraction:   "搜打撤",
	modeTeam5v5:      "团队竞技 5V5",
	modeSurvival:     "生存波次",
	modeBattleRoyale: "大逃杀",
}

type roomStatus struct {
	Sandbox      string `json:"sandbox"`
	Mode         string `json:"mode"`
	Name         string `json:"name"`
	Map          string `json:"map"`      // 房间实际地图 id
	MapName      string `json:"map_name"` // 地图中文名
	Players      int    `json:"players"`
	EnemiesAlive int    `json:"enemies_alive"`
	EnemiesTotal int    `json:"enemies_total"`
	CratesOpened int    `json:"crates_opened"`
	CratesTotal  int    `json:"crates_total"`
	ScoreBlue    int    `json:"score_blue"`
	ScoreRed     int    `json:"score_red"`
	TargetScore  int    `json:"target_score"`
	Wave         int    `json:"wave"`
	Tick         int64  `json:"tick"`
	LastTickMs   int64  `json:"last_tick_ms_ago"`
}

// watchdogStatus 内层看门狗状态(/api/status 公开字段)。
type watchdogStatus struct {
	Checks      int64  `json:"checks"`
	Recoveries  int64  `json:"recoveries"`
	Panics      int64  `json:"panics"`
	LastCheckMs int64  `json:"last_check_ms_ago"`
	LastRecover string `json:"last_recovery,omitempty"`
	Goroutines  int    `json:"goroutines"`
	MemoryMB    int64  `json:"memory_mb"`
	Healthy     bool   `json:"healthy"`
}

type playerStatus struct {
	ID        int    `json:"id"`
	Name      string `json:"name"`
	Sandbox   string `json:"sandbox"`
	Room      string `json:"room"`
	RoomName  string `json:"room_name"`
	Team      string `json:"team,omitempty"`
	HP        int    `json:"hp"`
	Alive     bool   `json:"alive"`
	Extracted bool   `json:"extracted"`
	Kills     int    `json:"kills"`
	Deaths    int    `json:"deaths"`
	Coins     int    `json:"coins"`
}

// sandboxStatus /api/status 的 sandboxes 字段(沙盒池概览)。
type sandboxStatus struct {
	ID       int     `json:"id"`
	Name     string  `json:"name"`
	Players  int     `json:"players"`
	Rooms    int     `json:"rooms"`
	Pressure float64 `json:"pressure"`
}

type statusResponse struct {
	OK            bool            `json:"ok"`
	Server        string          `json:"server"`
	Version       string          `json:"version"`
	Protocol      int             `json:"protocol"`
	StartedAt     int64           `json:"started_at"`
	UptimeSec     int64           `json:"uptime_sec"`
	TotalPlayers  int             `json:"total_players"`
	Pressure      pressureStatus  `json:"pressure"`
	Authenticated bool            `json:"authenticated"`
	Sandboxes     []sandboxStatus `json:"sandboxes"`
	Rooms         []roomStatus    `json:"rooms"`
	Watchdog      watchdogStatus  `json:"watchdog"`
	Players       []playerStatus  `json:"players,omitempty"`
	Events        []adminEvent    `json:"events,omitempty"`
}

func (s *Server) buildStatus(full bool) statusResponse {
	resp := statusResponse{
		OK: true, Server: "STEEL FRONTLINE", Version: "3.3.2",
		Protocol: protocolVersion, StartedAt: s.startedAt.Unix(),
		UptimeSec: int64(time.Since(s.startedAt).Seconds()), Authenticated: full,
	}
	for _, sb := range s.sandboxSnapshot() {
		resp.Sandboxes = append(resp.Sandboxes, sandboxStatus{
			ID: sb.ID, Name: sb.Name, Players: sb.playerCount(),
			Rooms: len(sb.Rooms), Pressure: sb.pressure(),
		})
		for _, mode := range allModes {
			g := sb.Rooms[mode]
			g.mu.Lock()
			rs := roomStatus{
				Sandbox: sb.Name,
				Mode:    mode, Name: roomNames[mode], Map: g.mapID, MapName: g.def.name,
				Players:      len(g.players),
				EnemiesTotal: len(g.enemies), CratesTotal: len(g.crates),
				ScoreBlue: g.scoreBlue, ScoreRed: g.scoreRed,
				TargetScore: targetScore, Wave: g.wave, Tick: g.tick,
				LastTickMs: time.Since(g.lastTickAt).Milliseconds(),
			}
			for _, e := range g.enemies {
				if e.Alive {
					rs.EnemiesAlive++
				}
			}
			for _, c := range g.crates {
				if c.Opened {
					rs.CratesOpened++
				}
			}
			resp.TotalPlayers += rs.Players
			resp.Rooms = append(resp.Rooms, rs)
			if full {
				ids := make([]int, 0, len(g.players))
				for id := range g.players {
					ids = append(ids, id)
				}
				sort.Ints(ids)
				for _, id := range ids {
					p := g.players[id]
					resp.Players = append(resp.Players, playerStatus{
						ID: p.ID, Name: p.Name, Sandbox: sb.Name, Room: mode, RoomName: roomNames[mode],
						Team: p.Team, HP: p.HP, Alive: p.Alive, Extracted: p.Extracted,
						Kills: p.Kills, Deaths: p.Deaths, Coins: p.Coins,
					})
				}
			}
			g.mu.Unlock()
		}
	}
	resp.Pressure = s.currentPressure(resp.TotalPlayers)
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	s.wdMu.Lock()
	resp.Watchdog = watchdogStatus{
		Checks: s.wdChecks, Recoveries: s.wdRecoveries, Panics: s.wdPanics,
		LastRecover: s.wdLastRecover, Goroutines: runtime.NumGoroutine(),
		MemoryMB: int64(mem.Alloc / 1024 / 1024), Healthy: true,
	}
	if !s.wdLastCheckAt.IsZero() {
		resp.Watchdog.LastCheckMs = time.Since(s.wdLastCheckAt).Milliseconds()
	}
	s.wdMu.Unlock()
	for _, rs := range resp.Rooms {
		if rs.LastTickMs > 10000 {
			resp.Watchdog.Healthy = false
		}
	}
	if full {
		if resp.Players == nil {
			resp.Players = []playerStatus{}
		}
		s.adminMu.Lock()
		resp.Events = append([]adminEvent(nil), s.eventLog...)
		s.adminMu.Unlock()
		// 最新在前
		for i, j := 0, len(resp.Events)-1; i < j; i, j = i+1, j-1 {
			resp.Events[i], resp.Events[j] = resp.Events[j], resp.Events[i]
		}
	}
	return resp
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// validAdminToken 校验 Authorization: Bearer <token>,过期即删。
func (s *Server) validAdminToken(r *http.Request) bool {
	tok := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if tok == "" {
		return false
	}
	s.adminMu.Lock()
	defer s.adminMu.Unlock()
	exp, ok := s.adminTokens[tok]
	if !ok {
		return false
	}
	if time.Now().After(exp) {
		delete(s.adminTokens, tok)
		return false
	}
	return true
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	writeJSON(w, http.StatusOK, s.buildStatus(s.validAdminToken(r)))
}

// handleAdminLogin 管理员密码 + purpose=admin 滑块验证码 token 换短期
// token(2 小时,内存)。密码只校验哈希;验证码 token 一次性,先消费再验
// 密码(密码错需重新滑块,防在线爆破)。
func (s *Server) handleAdminLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"ok": false, "error": "method not allowed"})
		return
	}
	ip := clientIP(r)
	if locked, remain := s.adminLoginLocked(ip); locked {
		w.Header().Set("Retry-After", strconv.Itoa(remain))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"ok": false, "error": "登录失败次数过多,已锁定,请稍后再试"})
		return
	}
	var body struct {
		Password     string `json:"password"`
		CaptchaToken string `json:"captcha_token"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "请求格式错误"})
		return
	}
	if !s.consumeCaptchaToken(body.CaptchaToken, captchaPurposeAdmin) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": "验证码无效或已过期,请重新验证"})
		return
	}
	if !checkAdminPassword(body.Password) {
		if s.noteAdminLoginFail(ip) {
			s.recordEvent("", "security", "后台登录连续失败,已锁定 15 分钟")
		}
		writeJSON(w, http.StatusUnauthorized, map[string]any{"ok": false, "error": "密码错误"})
		return
	}
	s.clearAdminLoginFails(ip)
	raw := make([]byte, 32)
	if _, err := cryptorand.Read(raw); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "internal error"})
		return
	}
	tok := hex.EncodeToString(raw)
	s.adminMu.Lock()
	now := time.Now()
	for t, exp := range s.adminTokens { // 顺手清过期
		if now.After(exp) {
			delete(s.adminTokens, t)
		}
	}
	s.adminTokens[tok] = now.Add(2 * time.Hour)
	s.adminMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token": tok, "expires_in": 7200})
}

func (s *Server) serveAdmin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = io.WriteString(w, adminHTML)
}

// adminHTML 后端管理页(内嵌单文件,无外部资源)。
const adminHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>STEEL FRONTLINE · 后端管理</title>
<style>
*{box-sizing:border-box;margin:0;padding:0}
:root{--bg:#0d1117;--panel:#161c26;--panel2:#1c2432;--line:#2a3446;--text:#e8edf5;--muted:#8b98ad;--amber:#f5a623;--orange:#ff7a1a;--green:#2ecc71;--yellow:#f1c40f;--red:#e74c3c;--blue:#4da3ff}
body{background:radial-gradient(1100px 520px at 50% -120px,#24314a 0%,var(--bg) 60%);color:var(--text);font-family:"PingFang SC","Microsoft YaHei",system-ui,-apple-system,sans-serif;min-height:100vh;padding:22px 16px 40px}
.wrap{max-width:1120px;margin:0 auto}
header{display:flex;flex-wrap:wrap;align-items:center;gap:14px;margin-bottom:18px}
.logo{width:52px;height:52px;border-radius:14px;background:linear-gradient(145deg,var(--orange),var(--amber));display:flex;align-items:center;justify-content:center;font-size:27px;font-weight:900;color:#1a1206;box-shadow:0 8px 24px rgba(255,122,26,.35)}
h1{font-size:30px;letter-spacing:1px}
h1 small{display:block;font-size:14px;color:var(--muted);font-weight:500;letter-spacing:2px;margin-top:2px}
.pills{margin-left:auto;display:flex;flex-wrap:wrap;gap:8px}
.pill{background:var(--panel);border:1px solid var(--line);border-radius:999px;padding:7px 14px;font-size:14px;color:var(--muted)}
.pill b{color:var(--text);font-size:15px}
.dot{display:inline-block;width:9px;height:9px;border-radius:50%;background:var(--green);margin-right:6px;box-shadow:0 0 8px var(--green)}
.dot.bad{background:var(--red);box-shadow:0 0 8px var(--red)}
.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(300px,1fr));gap:14px;margin-bottom:14px}
.card{background:linear-gradient(180deg,var(--panel2),var(--panel));border:1px solid var(--line);border-radius:16px;padding:18px;box-shadow:0 10px 28px rgba(0,0,0,.35)}
.card h2{font-size:19px;margin-bottom:12px;display:flex;align-items:center;gap:8px}
.card h2 .tag{margin-left:auto;font-size:12px;color:var(--amber);border:1px solid rgba(245,166,35,.5);padding:2px 9px;border-radius:999px;font-weight:600}
.big{font-size:42px;font-weight:800;line-height:1}
.big small{font-size:15px;color:var(--muted);font-weight:500}
.stats{display:grid;grid-template-columns:1fr 1fr;gap:10px 14px;margin-top:14px}
.stat{background:rgba(255,255,255,.03);border:1px solid rgba(255,255,255,.05);border-radius:10px;padding:9px 12px}
.stat .k{font-size:12px;color:var(--muted);letter-spacing:1px}
.stat .v{font-size:19px;font-weight:700;margin-top:2px}
.bar{height:8px;background:#0a0e14;border-radius:99px;overflow:hidden;margin-top:6px}
.bar i{display:block;height:100%;background:linear-gradient(90deg,var(--orange),var(--amber));border-radius:99px;transition:width .5s}
.score{display:flex;align-items:center;justify-content:center;gap:16px;font-size:40px;font-weight:800;margin:6px 0 2px}
.score .blue{color:var(--blue)}.score .red{color:#ff6b5e}.score .vs{font-size:16px;color:var(--muted)}
.wd-row{display:flex;align-items:center;gap:10px;padding:9px 0;border-bottom:1px solid rgba(255,255,255,.05);font-size:15px}
.wd-row:last-child{border-bottom:none}
.lamp{width:12px;height:12px;border-radius:50%;flex:none}
.lamp.g{background:var(--green);box-shadow:0 0 9px var(--green)}
.lamp.y{background:var(--yellow);box-shadow:0 0 9px var(--yellow)}
.lamp.r{background:var(--red);box-shadow:0 0 9px var(--red)}
.wd-row .sub{margin-left:auto;color:var(--muted);font-size:13px;text-align:right}
table{width:100%;border-collapse:collapse;font-size:15px}
th{text-align:left;color:var(--muted);font-size:12px;letter-spacing:1px;padding:8px 8px;border-bottom:1px solid var(--line)}
td{padding:10px 8px;border-bottom:1px solid rgba(255,255,255,.05);vertical-align:middle}
tr:last-child td{border-bottom:none}
.hpbar{width:90px;height:7px;background:#0a0e14;border-radius:99px;overflow:hidden;display:inline-block;vertical-align:middle;margin-right:7px}
.hpbar i{display:block;height:100%;background:var(--green)}
.badge{font-size:12px;padding:2px 8px;border-radius:999px;border:1px solid var(--line);color:var(--muted);white-space:nowrap}
.badge.on{color:var(--green);border-color:rgba(46,204,113,.5)}
.badge.off{color:var(--red);border-color:rgba(231,76,60,.5)}
.empty{color:var(--muted);text-align:center;padding:26px 0;font-size:15px}
.events{max-height:340px;overflow:auto}
.ev{display:flex;gap:10px;padding:8px 2px;border-bottom:1px solid rgba(255,255,255,.05);font-size:14px;align-items:baseline}
.ev:last-child{border-bottom:none}
.ev time{color:var(--muted);font-size:12px;flex:none;font-variant-numeric:tabular-nums}
.ev .room{flex:none;font-size:12px;color:var(--amber)}
.pressure-num{font-size:64px;font-weight:900;line-height:1}
.pressure-bar{height:16px;background:#0a0e14;border-radius:99px;overflow:hidden;margin:14px 0 10px}
.pressure-bar i{display:block;height:100%;border-radius:99px;transition:width .5s,background .5s}
.pressure-sub{color:var(--muted);font-size:13px;line-height:1.7}
.captcha{width:100%;max-width:340px}
.captcha-stage{position:relative;width:100%;border-radius:11px;overflow:hidden;border:1px solid var(--line);background:#0a0e14;line-height:0}
.captcha-stage img.bg{width:100%;display:block}
.captcha-stage img.piece{position:absolute;left:0;filter:drop-shadow(0 2px 6px rgba(0,0,0,.6))}
.captcha-row{display:flex;align-items:center;gap:10px;margin-top:10px}
.captcha-row input[type=range]{flex:1;accent-color:var(--amber);height:28px}
.captcha-row button{padding:8px 14px;font-size:14px}
.login{display:flex;flex-wrap:wrap;gap:10px;align-items:center}
.login input{flex:1;min-width:200px;background:#0a0e14;border:1px solid var(--line);border-radius:11px;color:var(--text);font-size:17px;padding:13px 15px;outline:none}
.login input:focus{border-color:var(--amber)}
button{background:linear-gradient(145deg,var(--orange),var(--amber));border:none;border-radius:11px;color:#1a1206;font-size:16px;font-weight:800;padding:13px 26px;cursor:pointer}
button:active{transform:scale(.98)}
.err{color:var(--red);font-size:14px;width:100%}
.note{color:var(--muted);font-size:13px;margin-top:10px;line-height:1.6}
footer{color:var(--muted);text-align:center;font-size:13px;margin-top:20px}
@media(max-width:640px){h1{font-size:24px}.pills{margin-left:0}.big{font-size:34px}th:nth-child(4),td:nth-child(4){display:none}}
</style>
</head>
<body>
<div class="wrap">
<header>
  <div class="logo">火</div>
  <h1>STEEL FRONTLINE<small>钢铁前线 · 后端管理</small></h1>
  <div class="pills">
    <span class="pill"><span class="dot" id="onlineDot"></span><b id="onlineText">连接中…</b></span>
    <span class="pill">版本 <b id="ver">-</b></span>
    <span class="pill">运行时长 <b id="uptime">-</b></span>
    <span class="pill">在线玩家 <b id="total">0</b></span>
  </div>
</header>

<div class="grid">
  <div class="card">
    <h2>🌡 服务器压力<span class="tag" id="pressureTag">-</span></h2>
    <div class="pressure-num" id="pressureNum">-</div>
    <div class="pressure-bar"><i id="pressureBar" style="width:0%"></i></div>
    <div class="pressure-sub" id="pressureSub">加载中…</div>
  </div>
  <div class="card">
    <h2>🗺 地图与模式<span class="tag">空房首人定图</span></h2>
    <div class="pressure-sub" style="font-size:14px">工业仓储 / 港口码头 / 山地哨所 / 城市街区 / 沙漠油田 / 雪原基地 / 丛林村落七张地图；搜打撤 / 团队竞技 / 生存波次 / 大逃杀四种模式。房间为空时由首个加入的玩家选图，房间有人时新玩家跟随房间现有地图。联机无密码，需通过滑块验证；压力评分达到 85 或人数达上限时新玩家会被提示稍后再试。</div>
  </div>
</div>

<div class="card" style="margin-bottom:14px">
  <h2>📦 沙盒池<span class="tag" id="sandboxTag">单进程多沙盒</span></h2>
  <div id="sandboxes"><div class="empty">加载中…</div></div>
  <div class="note">每个沙盒是一组独立的四模式房间（单进程内多沙盒，非多台物理机）；初始 2 个常驻，单沙盒满 32 人自动扩容（上限 8 个），空的非初始沙盒自动回收。玩家按负载分配，同模式已有人的沙盒优先。</div>
</div>

<div class="grid" id="rooms"></div>

<div class="grid">
  <div class="card">
    <h2>🛡 看门狗<span class="tag" id="wdTag">内层守护</span></h2>
    <div id="watchdog"></div>
    <div class="note" id="wdNote"></div>
  </div>
  <div class="card" id="loginCard">
    <h2>🔐 管理员登录</h2>
    <div class="login">
      <input type="password" id="pwd" placeholder="输入管理员密码" autocomplete="current-password">
      <div class="captcha">
        <div class="captcha-stage" id="capStage">
          <img class="bg" id="capBg" alt="验证码背景">
          <img class="piece" id="capPiece" alt="拼图块">
        </div>
        <div class="captcha-row">
          <input type="range" id="capSlider" min="0" max="1000" value="0">
          <button type="button" id="capRefresh">换一张</button>
        </div>
        <div class="note">拖动滑杆，把拼图块对准背景图中的缺口后点登录。</div>
      </div>
      <button id="loginBtn">登录</button>
      <div class="err" id="loginErr"></div>
    </div>
    <div class="note">未登录时只显示公开概览（房间人数、地图与压力评分）。管理员密码 + 滑块验证码登录后可看玩家列表与最近事件，凭证 2 小时有效。</div>
  </div>
</div>

<div class="card" style="margin-bottom:14px">
  <h2>👥 玩家列表<span class="tag" id="playerTag">需登录</span></h2>
  <div id="players"><div class="empty">登录后显示在线玩家详情</div></div>
</div>

<div class="card">
  <h2>📜 最近事件<span class="tag">最近 100 条</span></h2>
  <div class="events" id="events"><div class="empty">登录后显示加入 / 击杀 / 撤离 / 看门狗恢复等事件</div></div>
</div>

<footer>每 2 秒自动刷新 · STEEL FRONTLINE 联机服务端</footer>
</div>
<script>
var token=sessionStorage.getItem('adminToken')||'';
function esc(s){return String(s==null?'':s).replace(/[&<>"']/g,function(c){return{'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]})}
function fmtUptime(sec){sec=Math.max(0,sec|0);var d=sec/86400|0,h=sec%86400/3600|0,m=sec%3600/60|0,s=sec%60;if(d)return d+'天 '+h+'时 '+m+'分';if(h)return h+'时 '+m+'分 '+s+'秒';if(m)return m+'分 '+s+'秒';return s+'秒'}
function lamp(ms){return ms>10000?'r':(ms>2000?'y':'g')}
function roomCard(r){
  var extra='';
  if(r.mode==='extraction'){
    var pct=r.crates_total?Math.round((r.crates_total-r.crates_opened)/r.crates_total*100):0;
    extra='<div class="stat"><div class="k">物资箱剩余</div><div class="v">'+(r.crates_total-r.crates_opened)+' / '+r.crates_total+'</div><div class="bar"><i style="width:'+pct+'%"></i></div></div>'
      +'<div class="stat"><div class="k">撤离点</div><div class="v">南侧 (0, 44)</div></div>';
  }else if(r.mode==='team5v5'){
    extra='<div style="grid-column:1/-1"><div class="score"><span class="blue">'+r.score_blue+'</span><span class="vs">蓝队 VS 红队 · 先到 '+r.target_score+' 分</span><span class="red">'+r.score_red+'</span></div></div>';
  }else if(r.mode==='battleroyale'){
    extra='<div class="stat"><div class="k">参战者存活</div><div class="v">'+(r.players+r.enemies_alive)+' / 12</div></div>'
      +'<div class="stat"><div class="k">物资箱剩余</div><div class="v">'+(r.crates_total-r.crates_opened)+' / '+r.crates_total+'</div></div>';
  }else{
    extra='<div class="stat"><div class="k">当前波次</div><div class="v">第 '+r.wave+' 波</div></div>'
      +'<div class="stat"><div class="k">本波敌人</div><div class="v">'+r.enemies_alive+' 存活</div></div>';
  }
  return '<div class="card"><h2>'+esc(r.sandbox||'')+' · '+esc(r.name)+'<span class="tag">🗺 '+esc(r.map_name||r.map||'-')+'</span></h2>'
    +'<div class="big">'+r.players+' <small>名玩家在线</small></div>'
    +'<div class="stats">'
    +'<div class="stat"><div class="k">敌人存活</div><div class="v">'+r.enemies_alive+' / '+r.enemies_total+'</div></div>'
    +'<div class="stat"><div class="k">房间心跳</div><div class="v">'+(r.last_tick_ms_ago<1000?'正常':(r.last_tick_ms_ago/1000).toFixed(1)+' 秒前')+'</div></div>'
    +extra+'</div></div>';
}
function renderPressure(d){
  var pr=d.pressure||{score:0,level:'low',players:0,tick_ms:0,goroutines:0,mem_mb:0,busy:false};
  var score=Math.max(0,Math.min(100,pr.score||0));
  var hue=Math.round(120-score*1.2); // 绿(120) -> 黄 -> 橙 -> 红(0)
  var color='hsl('+hue+',85%,55%)';
  var num=document.getElementById('pressureNum');
  num.textContent=score.toFixed(1);num.style.color=color;
  var bar=document.getElementById('pressureBar');
  bar.style.width=score+'%';bar.style.background=color;
  var lv={low:'流畅',medium:'中等',high:'较高',critical:'繁忙'}[pr.level]||pr.level;
  document.getElementById('pressureTag').textContent=pr.busy?'繁忙 · 拒绝新玩家':lv;
  document.getElementById('pressureSub').textContent=
    '等级 '+lv+' · 在线玩家 '+pr.players+' 人 · tick 平均 '+(pr.tick_ms||0).toFixed(2)+' ms'
    +' · goroutine '+pr.goroutines+' · 内存 '+(pr.mem_mb||0).toFixed(1)+' MB'
    +(pr.busy?' · 已达繁忙阈值，新玩家将被提示稍后再试':'');
}
function renderWatchdog(d){
  var wd=d.watchdog||{},rooms=d.rooms||[];
  var worst=0;rooms.forEach(function(r){worst=Math.max(worst,r.last_tick_ms_ago||0)});
  var rows='';
  rows+='<div class="wd-row"><span class="lamp '+lamp(worst)+'"></span>房间 tick 心跳<span class="sub">最慢 '+(worst<1000?'正常':(worst/1000).toFixed(1)+' 秒')+'</span></div>';
  rows+='<div class="wd-row"><span class="lamp '+(wd.panics>0?'y':'g')+'"></span>panic 恢复<span class="sub">已恢复 '+(wd.panics||0)+' 次</span></div>';
  rows+='<div class="wd-row"><span class="lamp '+(wd.healthy?'g':'r')+'"></span>健康检查<span class="sub">已检查 '+(wd.checks||0)+' 次</span></div>';
  rows+='<div class="wd-row"><span class="lamp '+(wd.recoveries>0?'y':'g')+'"></span>停滞自动恢复<span class="sub">已恢复 '+(wd.recoveries||0)+' 次</span></div>';
  rows+='<div class="wd-row"><span class="lamp g"></span>进程资源<span class="sub">goroutine '+(wd.goroutines||0)+' · 内存 '+(wd.memory_mb||0)+' MB</span></div>';
  document.getElementById('watchdog').innerHTML=rows;
  document.getElementById('wdTag').textContent=wd.healthy?'全部正常':'异常';
  document.getElementById('wdNote').textContent=wd.last_recovery?('最近恢复：'+wd.last_recovery):'每 5 秒检查全部沙盒房间心跳，停滞超过 10 秒自动重置该房间并回收空沙盒；单个连接或房间 panic 不影响整个进程。';
}
function renderPlayers(d){
  var el=document.getElementById('players');
  document.getElementById('playerTag').textContent=d.authenticated?((d.players||[]).length+' 人'):'需登录';
  if(!d.authenticated){el.innerHTML='<div class="empty">登录后显示在线玩家详情</div>';return}
  if(!d.players||!d.players.length){el.innerHTML='<div class="empty">当前没有玩家在线</div>';return}
  var h='<table><tr><th>玩家</th><th>沙盒 · 房间</th><th>血量</th><th>状态</th><th>击杀</th><th>死亡</th><th>金币</th></tr>';
  d.players.forEach(function(p){
    var hp=Math.max(0,Math.min(100,p.hp));
    var st=p.extracted?'<span class="badge on">已撤离</span>':(p.alive?'<span class="badge on">存活</span>':'<span class="badge off">阵亡</span>');
    h+='<tr><td><b>'+esc(p.name)+'</b>'+(p.team?' <span class="badge">蓝队</span>':'')+'</td><td>'+esc(p.sandbox||'')+' · '+esc(p.room_name)+'</td>'
      +'<td><span class="hpbar"><i style="width:'+hp+'%;background:'+(hp>50?'var(--green)':hp>25?'var(--yellow)':'var(--red)')+'"></i></span>'+p.hp+'</td>'
      +'<td>'+st+'</td><td>'+p.kills+'</td><td>'+p.deaths+'</td><td>'+p.coins+'</td></tr>';
  });
  el.innerHTML=h+'</table>';
}
var roomNames={extraction:'搜打撤',team5v5:'团队竞技',survival:'生存波次',battleroyale:'大逃杀','':'系统'};
function renderSandboxes(d){
  var el=document.getElementById('sandboxes');
  var list=d.sandboxes||[];
  document.getElementById('sandboxTag').textContent=list.length+' 个沙盒 · 单进程多沙盒';
  if(!list.length){el.innerHTML='<div class="empty">暂无沙盒数据</div>';return}
  var h='<table><tr><th>沙盒</th><th>玩家</th><th>房间</th><th>压力</th></tr>';
  list.forEach(function(sb){
    var score=Math.max(0,Math.min(100,sb.pressure||0));
    var hue=Math.round(120-score*1.2);
    h+='<tr><td><b>'+esc(sb.name)+'</b></td><td>'+sb.players+' / 32</td><td>'+sb.rooms+'</td>'
      +'<td><span style="color:hsl('+hue+',85%,55%);font-weight:800">'+score.toFixed(1)+'</span></td></tr>';
  });
  el.innerHTML=h+'</table>';
}
function renderEvents(d){
  var el=document.getElementById('events');
  if(!d.authenticated){el.innerHTML='<div class="empty">登录后显示加入 / 击杀 / 撤离 / 看门狗恢复等事件</div>';return}
  if(!d.events||!d.events.length){el.innerHTML='<div class="empty">暂无事件</div>';return}
  el.innerHTML=d.events.map(function(e){
    var t=new Date(e.time*1000);
    var hh=('0'+t.getHours()).slice(-2)+':'+('0'+t.getMinutes()).slice(-2)+':'+('0'+t.getSeconds()).slice(-2);
    return '<div class="ev"><time>'+hh+'</time><span class="room">'+esc(roomNames[e.room]||e.room)+'</span><span>'+esc(e.text)+'</span></div>';
  }).join('');
}
function refresh(){
  var headers=token?{'Authorization':'Bearer '+token}:{};
  fetch('/api/status',{headers:headers}).then(function(r){return r.json()}).then(function(d){
    document.getElementById('onlineDot').className='dot';
    document.getElementById('onlineText').textContent='服务器在线';
    document.getElementById('ver').textContent='v'+d.version+' · 协议 v'+d.protocol;
    document.getElementById('uptime').textContent=fmtUptime(d.uptime_sec);
    document.getElementById('total').textContent=d.total_players;
    document.getElementById('rooms').innerHTML=(d.rooms||[]).map(roomCard).join('');
    renderPressure(d);renderSandboxes(d);renderWatchdog(d);renderPlayers(d);renderEvents(d);
    if(d.authenticated){document.getElementById('loginCard').style.display='none'}
    else if(token){token='';sessionStorage.removeItem('adminToken');document.getElementById('loginCard').style.display=''}
  }).catch(function(){
    document.getElementById('onlineDot').className='dot bad';
    document.getElementById('onlineText').textContent='连接失败';
  });
}
var cap={id:'',pieceY:0,pieceW:48,width:320};
function capX(){ // 拼图块左边缘 / 背景宽(0..1),与服务端校验口径一致
  var v=document.getElementById('capSlider').value/1000;
  return v*(1-cap.pieceW/cap.width);
}
function capLayout(){
  var stage=document.getElementById('capStage');
  var piece=document.getElementById('capPiece');
  var w=stage.clientWidth||320;
  piece.style.width=(cap.pieceW/cap.width*100)+'%';
  piece.style.top=(cap.pieceY*w*0.5)+'px'; // 背景高宽比 160/320
  piece.style.left=(capX()*100)+'%';
}
function loadCaptcha(){
  fetch('/api/captcha?purpose=admin').then(function(r){return r.json()}).then(function(d){
    cap.id=d.id;cap.pieceY=d.piece_y;cap.pieceW=d.piece_width||48;cap.width=d.width||320;
    document.getElementById('capBg').src='data:image/png;base64,'+d.bg_png_b64;
    document.getElementById('capPiece').src='data:image/png;base64,'+d.piece_png_b64;
    document.getElementById('capSlider').value=0;
    capLayout();
  }).catch(function(){document.getElementById('loginErr').textContent='验证码加载失败，请刷新页面'});
}
function login(){
  var pwd=document.getElementById('pwd').value;
  var err=document.getElementById('loginErr');err.textContent='';
  if(!cap.id){err.textContent='验证码未加载，请点换一张';return}
  fetch('/api/captcha/verify',{method:'POST',headers:{'Content-Type':'application/json'},
    body:JSON.stringify({id:cap.id,x:capX()})})
  .then(function(r){return r.json()})
  .then(function(v){
    if(!v.ok||!v.token){err.textContent='滑块位置不对，请重试';loadCaptcha();return null}
    return fetch('/api/admin/login',{method:'POST',headers:{'Content-Type':'application/json'},
      body:JSON.stringify({password:pwd,captcha_token:v.token})})
      .then(function(r){return r.json().then(function(d){return{ok:r.ok,d:d}})});
  })
  .then(function(x){
    if(!x)return;
    if(x.ok&&x.d.token){token=x.d.token;sessionStorage.setItem('adminToken',token);document.getElementById('pwd').value='';refresh()}
    else{err.textContent=(x.d&&x.d.error)||'密码错误，请重试';loadCaptcha()}
  }).catch(function(){err.textContent='网络错误，请重试';loadCaptcha()});
}
document.getElementById('capSlider').addEventListener('input',capLayout);
document.getElementById('capRefresh').addEventListener('click',loadCaptcha);
window.addEventListener('resize',capLayout);
loadCaptcha();
document.getElementById('loginBtn').addEventListener('click',login);
document.getElementById('pwd').addEventListener('keydown',function(e){if(e.key==='Enter')login()});
refresh();setInterval(refresh,2000);
</script>
</body>
</html>
`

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

// webAssetVersion 网页版静态资源的内容版本(12 位十六进制)。
// 版本由 webDir 顶层非 html 文件的内容哈希决定:文件内容不变时版本不变,
// 服务器重启/重新部署(文件 modtime 变化)不会让浏览器重下 35MB 的 wasm;
// 任一资源内容变化时版本必变,index.html 改写出的带版本 URL 随之变化,
// 浏览器自然下载新版,不会拿到旧缓存。结果按文件 size+modtime 签名缓存,
// 签名不变时不重复哈希。无资源文件时返回空串。
func (s *Server) webAssetVersion(webAbs string) string {
	entries, err := os.ReadDir(webAbs)
	if err != nil {
		return ""
	}
	names := make([]string, 0, len(entries))
	stats := make(map[string]os.FileInfo, len(entries))
	for _, e := range entries {
		if e.IsDir() || strings.HasSuffix(strings.ToLower(e.Name()), ".html") {
			continue
		}
		st, err := e.Info()
		if err != nil {
			continue
		}
		names = append(names, e.Name())
		stats[e.Name()] = st
	}
	if len(names) == 0 {
		return ""
	}
	sort.Strings(names)
	var sig strings.Builder
	for _, name := range names {
		st := stats[name]
		fmt.Fprintf(&sig, "%s:%d:%d;", name, st.Size(), st.ModTime().UnixNano())
	}
	s.webVerMu.Lock()
	defer s.webVerMu.Unlock()
	if s.webVer != "" && s.webVerSig == sig.String() {
		return s.webVer
	}
	h := sha256.New()
	for _, name := range names {
		f, err := os.Open(filepath.Join(webAbs, name))
		if err != nil {
			return ""
		}
		_, _ = io.WriteString(h, name+"\x00")
		_, err = io.Copy(h, f)
		f.Close()
		if err != nil {
			return ""
		}
	}
	s.webVer = hex.EncodeToString(h.Sum(nil))[:12]
	s.webVerSig = sig.String()
	return s.webVer
}

// isWebVersionSegment 判断文件名中间段是否为 12 位十六进制版本段。
func isWebVersionSegment(seg string) bool {
	if len(seg) != 12 {
		return false
	}
	for _, c := range seg {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// splitVersionedWebName 把 index.<版本>.wasm / index.<版本>.audio.worklet.js
// 这类带版本文件名拆成原文件名与版本段;不匹配时 ok=false。
func splitVersionedWebName(base string) (orig, ver string, ok bool) {
	parts := strings.Split(base, ".")
	if len(parts) < 3 || !isWebVersionSegment(parts[1]) {
		return "", "", false
	}
	return parts[0] + "." + strings.Join(parts[2:], "."), parts[1], true
}

// rewriteIndexHTML 把 Godot 导出的 index.html 里的资源引用改写为带内容
// 版本的文件名:index.js -> index.<版本>.js,executable "index" ->
// "index.<版本>",引擎据此加载 index.<版本>.wasm / .pck /
// .audio.worklet.js,fileSizes 的键同步改写。版本为空或已改写时原样返回。
func rewriteIndexHTML(html []byte, ver string) []byte {
	if ver == "" || bytes.Contains(html, []byte("index."+ver+".")) {
		return html
	}
	// 先改带扩展名的引用(index. -> index.<版本>.),再改 executable;
	// 顺序反了会把 executable 里的 index.<版本> 再改一遍。
	out := bytes.ReplaceAll(html, []byte("index."), []byte("index."+ver+"."))
	out = bytes.ReplaceAll(out, []byte(`"executable":"index"`),
		[]byte(`"executable":"index.`+ver+`"`))
	return out
}

// serveWeb webDir 存在且含 index.html 时托管静态文件,返回 true 表示已处理
// (含 404/拒绝)。无 web/ 时返回 false,根路径走状态页。防目录穿越:
// 清洗路径后校验目标仍在 webDir 内,含 .. 段的请求直接拒绝。
//
// 缓存策略(二次打开不重下大文件):
//   - index.html:no-cache + ETag,每次打开只发条件请求,未变回 304;
//     正文里的资源引用被改写为带内容版本的文件名。
//   - 带当前版本段的资源(index.<版本>.wasm 等):内容与 URL 一一对应,
//     public, max-age=31536000, immutable,浏览器一年内直接用本地缓存,
//     不发请求;发新版时版本段变化,自动下载新文件。
//   - 无版本段的直链资源与旧版本段资源:no-cache + ETag 条件请求,
//     未变回 304,不重下正文,也不会把旧内容钉死在缓存里。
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
	// 带版本段的资源名映射回真实文件;真实文件优先(同名文件存在时不映射)。
	reqVer := ""
	if st, err := os.Stat(target); err != nil || st.IsDir() {
		if orig, ver, ok := splitVersionedWebName(filepath.Base(target)); ok {
			mapped := filepath.Join(filepath.Dir(target), orig)
			if mst, merr := os.Stat(mapped); merr == nil && !mst.IsDir() {
				target, reqVer = mapped, ver
			}
		}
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
	// Godot 网页版需要跨源隔离(SharedArrayBuffer)
	w.Header().Set("Cross-Origin-Opener-Policy", "same-origin")
	w.Header().Set("Cross-Origin-Embedder-Policy", "require-corp")
	if ct, ok := webMIME[strings.ToLower(filepath.Ext(target))]; ok {
		w.Header().Set("Content-Type", ct)
	}
	base := filepath.Base(target)
	if strings.HasSuffix(strings.ToLower(base), ".html") {
		raw, err := os.ReadFile(target)
		if err != nil {
			http.NotFound(w, r)
			return true
		}
		body := rewriteIndexHTML(raw, s.webAssetVersion(webAbs))
		sum := sha256.Sum256(body)
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])[:16]+`"`)
		http.ServeContent(w, r, base, st.ModTime(), bytes.NewReader(body))
		return true
	}
	f, err := os.Open(target)
	if err != nil {
		http.NotFound(w, r)
		return true
	}
	defer f.Close()
	if reqVer != "" && reqVer == s.webAssetVersion(webAbs) {
		// URL 含当前内容版本:内容不变 URL 不变,可长期 immutable 缓存。
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("ETag", `"`+reqVer+"-"+base+`"`)
	} else {
		// 直链或旧版本:存缓存但每次条件校验,未变 304 不重下正文。
		w.Header().Set("Cache-Control", "public, no-cache")
		w.Header().Set("ETag", fmt.Sprintf(`"%x-%x"`, st.Size(), st.ModTime().UnixNano()))
	}
	http.ServeContent(w, r, base, st.ModTime(), f)
	return true
}

// ---------------------------------------------------------------------------
// 联机大厅组队(v3.2):创建队伍(6 位队伍码)/凭码加入/准备/队长开局。
// 流程:客户端先过滑块(purpose=join token 在建/加队时消费一次),之后本连接
// 处于大厅会话;队长 party_start 时全队一起进同一模式房间(welcome+快照
// party 标识),队伍随即解散。快速匹配 join 流程不变。
// ---------------------------------------------------------------------------

const (
	partyMaxMembers = 4
	partyIdleTTL    = 30 * time.Minute // 队伍无活动过期清理
	partyCodeLen    = 6
	// 队伍码字母表:去掉易混淆的 0/O/1/I/L
	partyCodeAlphabet = "ABCDEFGHJKMNPQRSTUVWXYZ23456789"
)

type partyMember struct {
	ID    int
	Name  string
	Ready bool
	conn  *Conn
}

type party struct {
	Code       string
	LeaderID   int
	Members    []*partyMember
	Mode       string
	Map        string
	CreatedAt  time.Time
	LastActive time.Time
}

func (pt *party) member(id int) *partyMember {
	for _, m := range pt.Members {
		if m.ID == id {
			return m
		}
	}
	return nil
}

// stateMsg 队伍状态全量下发(成员列表/队长/准备/模式/地图),you 为接收者成员 id。
func (pt *party) stateMsg(you int) map[string]any {
	members := make([]map[string]any, 0, len(pt.Members))
	for _, m := range pt.Members {
		members = append(members, map[string]any{
			"id": m.ID, "name": m.Name, "ready": m.Ready,
			"leader": m.ID == pt.LeaderID,
		})
	}
	return map[string]any{
		"t": "party_state", "code": pt.Code, "leader": pt.LeaderID,
		"you": you, "mode": pt.Mode, "map": pt.Map,
		"max": partyMaxMembers, "members": members,
	}
}

func (pt *party) broadcastState() {
	for _, m := range pt.Members {
		if m.conn == nil {
			continue
		}
		data, _ := json.Marshal(pt.stateMsg(m.ID))
		select {
		case m.conn.send <- data:
		case <-m.conn.done:
		default:
		}
	}
}

func sendPartyError(c *Conn, code, message string) {
	data, _ := json.Marshal(map[string]any{
		"t": "party_error", "code": code, "message": message,
	})
	select {
	case c.send <- data:
	case <-c.done:
	default:
	}
}

// cleanupPartiesLocked 清理过期/空队伍。须持有 partyMu。
func (s *Server) cleanupPartiesLocked(now time.Time) {
	for code, pt := range s.parties {
		if len(pt.Members) == 0 || now.Sub(pt.LastActive) > partyIdleTTL {
			for _, m := range pt.Members {
				if m.conn != nil {
					m.conn.clearPartyRef()
				}
			}
			delete(s.parties, code)
		}
	}
}

func (s *Server) newPartyCodeLocked() string {
	for {
		b := make([]byte, partyCodeLen)
		for i := range b {
			b[i] = partyCodeAlphabet[rand.Intn(len(partyCodeAlphabet))]
		}
		code := string(b)
		if _, exists := s.parties[code]; !exists {
			return code
		}
	}
}

// partyCreate 建队:调用方已完成滑块校验。返回队伍与成员。
func (s *Server) partyCreate(c *Conn, name, mode, mapID string) (*party, *partyMember) {
	s.partyMu.Lock()
	defer s.partyMu.Unlock()
	now := time.Now()
	s.cleanupPartiesLocked(now)
	pt := &party{
		Code: s.newPartyCodeLocked(), Mode: mode, Map: mapID,
		CreatedAt: now, LastActive: now,
	}
	m := &partyMember{ID: s.nextMemberID, Name: name, Ready: true, conn: c}
	s.nextMemberID++
	pt.LeaderID = m.ID
	pt.Members = append(pt.Members, m)
	s.parties[pt.Code] = pt
	c.setPartyRef(pt.Code, m.ID, name)
	s.recordEvent("", "party", name+" 创建了队伍 "+pt.Code)
	return pt, m
}

// partyJoin 凭码加入。失败返回 (nil,nil,错误码,提示)。
func (s *Server) partyJoin(c *Conn, code, name string) (*party, *partyMember, string, string) {
	code = strings.ToUpper(strings.TrimSpace(code))
	s.partyMu.Lock()
	defer s.partyMu.Unlock()
	now := time.Now()
	s.cleanupPartiesLocked(now)
	pt, ok := s.parties[code]
	if !ok {
		return nil, nil, "party_not_found", "队伍不存在或已过期，请核对队伍码"
	}
	if len(pt.Members) >= partyMaxMembers {
		return nil, nil, "party_full", "队伍已满员"
	}
	m := &partyMember{ID: s.nextMemberID, Name: name, Ready: false, conn: c}
	s.nextMemberID++
	pt.Members = append(pt.Members, m)
	pt.LastActive = now
	c.setPartyRef(pt.Code, m.ID, name)
	s.recordEvent("", "party", name+" 加入了队伍 "+pt.Code)
	return pt, m, "", ""
}

// partyRemoveMember 把成员移出队伍(离开/被踢/断线共用):队长离开自动转让
// 给最早加入的成员;队伍空了删除。返回剩余队伍(已解散为 nil)。
func (s *Server) partyRemoveMember(c *Conn) *party {
	code, memberID := c.partyRef()
	if code == "" {
		return nil
	}
	s.partyMu.Lock()
	defer s.partyMu.Unlock()
	c.clearPartyRef()
	pt, ok := s.parties[code]
	if !ok {
		return nil
	}
	kept := pt.Members[:0]
	for _, m := range pt.Members {
		if m.ID != memberID {
			kept = append(kept, m)
		}
	}
	pt.Members = kept
	if len(pt.Members) == 0 {
		delete(s.parties, code)
		return nil
	}
	if pt.LeaderID == memberID {
		pt.LeaderID = pt.Members[0].ID
		pt.Members[0].Ready = true
	}
	pt.LastActive = time.Now()
	return pt
}

// partyOf 取连接当前队伍与成员(校验归属),不在队返回 nil。
func (s *Server) partyOf(c *Conn) (*party, *partyMember) {
	code, memberID := c.partyRef()
	if code == "" {
		return nil, nil
	}
	s.partyMu.Lock()
	defer s.partyMu.Unlock()
	s.cleanupPartiesLocked(time.Now())
	pt, ok := s.parties[code]
	if !ok {
		return nil, nil
	}
	m := pt.member(memberID)
	if m == nil || m.conn != c {
		return nil, nil
	}
	return pt, m
}

// partyStart 队长开局:全队一起进同一模式房间。失败返回错误码/提示,
// 队伍保留可重试;成功队伍解散,成员收到 party_started + welcome。
func (s *Server) partyStart(c *Conn, mode, mapID string) (string, string) {
	s.partyMu.Lock()
	pt, me := func() (*party, *partyMember) {
		code, memberID := c.partyRef()
		if code == "" {
			return nil, nil
		}
		p, ok := s.parties[code]
		if !ok {
			return nil, nil
		}
		return p, p.member(memberID)
	}()
	if pt == nil || me == nil {
		s.partyMu.Unlock()
		return "party_not_found", "队伍不存在或已过期"
	}
	if pt.LeaderID != me.ID {
		s.partyMu.Unlock()
		return "party_not_leader", "只有队长可以开始对局"
	}
	for _, m := range pt.Members {
		if m.ID != pt.LeaderID && !m.Ready {
			s.partyMu.Unlock()
			return "party_not_ready", "还有队员未准备"
		}
	}
	if mode != "" {
		pt.Mode = mode
	}
	if mapID != "" {
		pt.Map = mapID
	}
	if pressure := s.currentPressure(s.totalPlayers()); pressure.Busy ||
		!s.canAllocate(pt.Mode, len(pt.Members)) {
		s.partyMu.Unlock()
		return "busy", "服务器繁忙，请稍后再试"
	}
	// 先解散队伍再入场,避免开局途中重复操作
	members := append([]*partyMember(nil), pt.Members...)
	code, reqMap, partyMode := pt.Code, pt.Map, pt.Mode
	delete(s.parties, code)
	s.partyMu.Unlock()

	// 全队同沙盒:按负载分配一个沙盒的 mode 房间(满员自动扩容)
	sb, room := s.allocateRoom(partyMode, len(members))
	if room == nil {
		return "busy", "服务器繁忙，请稍后再试"
	}
	defer s.releaseReservation(sb, len(members))

	for _, m := range members {
		p := room.addPlayerParty(m.Name, m.conn, reqMap, code)
		if p == nil {
			sendPartyError(m.conn, "busy", "服务器繁忙，请稍后再试")
			continue
		}
		m.conn.setInGame(room)
		room.mu.Lock()
		actualMap := room.mapID
		welcome, _ := json.Marshal(welcomeMsg{
			T: "welcome", ID: p.ID, Name: p.Name,
			Spawn:   [3]float64{round2(p.X), eyeHeight, round2(p.Z)},
			Mode:    partyMode,
			Map:     actualMap,
			Sandbox: sb.Name,
			Region:  serverRegion,
			Tick:    room.tick,
			Players: len(room.players),
			Version: protocolVersion,
			Team:    p.Team,
			Party:   code,
		})
		room.mu.Unlock()
		started, _ := json.Marshal(map[string]any{
			"t": "party_started", "code": code,
			"mode": partyMode, "map": actualMap,
			"sandbox": sb.Name, "region": serverRegion,
		})
		// party_started 先于 welcome:客户端据此切对局场景,welcome 随后定出生点
		for _, data := range [][]byte{started, welcome} {
			select {
			case m.conn.send <- data:
			case <-m.conn.done:
			default:
			}
		}
		room.markReady(p.ID)
		room.broadcastEvent(event("join", map[string]any{
			"player": p.ID, "name": p.Name,
		}), p.ID)
	}
	s.recordEvent(partyMode, "party", "队伍 "+code+" 开局("+partyMode+","+sb.Name+")")
	return "", ""
}

// ---------------------------------------------------------------------------
// 客户端会话:join/state/shoot/loot/extract/ping
// ---------------------------------------------------------------------------

type clientMsg struct {
	T            string          `json:"t"`
	Name         string          `json:"name"`
	Mode         string          `json:"mode"`          // join 模式:extraction|team5v5|survival|battleroyale
	Map          string          `json:"map"`           // join 请求地图:warehouse|port|mountain|city|desert|snow|jungle(空=warehouse)
	CaptchaToken string          `json:"captcha_token"` // join 滑块验证码 token(purpose=join,一次性)
	Purpose      string          `json:"purpose"`       // captcha_request 用途(WS 通道仅 join)
	CaptchaID    string          `json:"captcha_id"`    // captcha_verify 挑战 id(避开 loot 的 id 字段)
	Version      int             `json:"version"`       // join 协议版本(v3)
	Code         string          `json:"code"`          // party_join 队伍码
	Ready        *bool           `json:"ready"`         // party_ready 准备状态
	Target       int             `json:"target"`        // party_kick 目标成员 id
	X            float64         `json:"x"`
	Y            float64         `json:"y"`
	Z            float64         `json:"z"`
	Yaw          float64         `json:"yaw"`
	Pitch        float64         `json:"pitch"`
	HP           int             `json:"hp"` // 忽略,以服务端为准
	OX           float64         `json:"ox"`
	OY           float64         `json:"oy"`
	OZ           float64         `json:"oz"`
	DX           float64         `json:"dx"`
	DY           float64         `json:"dy"`
	DZ           float64         `json:"dz"`
	Dmg          float64         `json:"dmg"`
	ID           *int            `json:"id"`      // loot 的物资箱 id(指针区分缺省与 0)
	FoodID       *int            `json:"food_id"` // eat 的食物 id
	Sprint       *bool           `json:"sprint"`  // state 冲刺标记(缺省按速度推断)
	Jump         *bool           `json:"jump"`    // state 跳跃标记(缺省按 y 抬升推断)
	TS           json.RawMessage `json:"ts"`      // ping 时间戳,原样回 pong
}

type welcomeMsg struct {
	T       string     `json:"t"`
	ID      int        `json:"id"`
	Name    string     `json:"name"`
	Spawn   [3]float64 `json:"spawn"`
	Mode    string     `json:"mode"`
	Map     string     `json:"map"`     // 房间实际地图(有人时可能与请求不同,客户端据此建场景)
	Sandbox string     `json:"sandbox"` // 分配到的沙盒名,如"沙盒-1"
	Region  string     `json:"region"`  // 部署区域"新加坡"
	Tick    int64      `json:"tick"`
	Players int        `json:"players"` // 当前房间玩家数(含自己)
	Version int        `json:"version"`
	Team    string     `json:"team,omitempty"`  // team5v5: "blue"
	Party   string     `json:"party,omitempty"` // 组队开局的队伍码
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if rec := recover(); rec != nil {
			s.notePanic("", fmt.Sprintf("玩家连接处理 panic 已恢复: %v", rec))
		}
	}()
	c, err := upgrade(w, r)
	if err != nil {
		log.Printf("ws upgrade 失败 (%s): %v", r.RemoteAddr, err)
		return
	}
	defer c.shutdown()
	go c.writePump()

	joinDeadline := time.Now().Add(wsJoinTimeout)
	msgTokens := wsMsgBurst
	lastMsgAt := time.Now()
	rateViolations, invalidMsgs := 0, 0
	defer func() {
		// 断线清理:大厅队伍移除成员(队长转让/空队解散并广播),对局移除玩家
		if pt := s.partyRemoveMember(c); pt != nil {
			pt.broadcastState()
		}
		if room, joined, _ := c.session(); joined && room != nil {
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
	// sendCaptchaResult 回 WS 滑块校验结果(经发送队列,不关连接)
	sendCaptchaResult := func(ok bool, token, errMsg string) {
		m := map[string]any{"t": "captcha_result", "type": "captcha_result", "ok": ok}
		if token != "" {
			m["token"] = token
		}
		if errMsg != "" {
			m["error"] = errMsg
		}
		data, _ := json.Marshal(m)
		select {
		case c.send <- data:
		case <-c.done:
		default:
		}
	}
	// sendCaptchaChallenge 下发 WS 滑块挑战:单帧装得下直接发,超限分两帧
	sendCaptchaChallenge := func(resp map[string]any) {
		resp["t"] = "captcha_challenge"
		resp["type"] = "captcha_challenge"
		data, _ := json.Marshal(resp)
		if len(data) <= wsCaptchaMaxFrame {
			select {
			case c.send <- data:
			case <-c.done:
			default:
			}
			return
		}
		bgMsg := map[string]any{
			"t": "captcha_challenge_bg", "type": "captcha_challenge_bg",
			"ok": true, "id": resp["id"], "bg_png_b64": resp["bg_png_b64"],
			"piece_y": resp["piece_y"], "width": resp["width"],
			"height": resp["height"], "piece_width": resp["piece_width"],
			"piece_height": resp["piece_height"],
		}
		if gapX, has := resp["gap_x"]; has {
			bgMsg["gap_x"] = gapX
		}
		pieceMsg := map[string]any{
			"t": "captcha_challenge_piece", "type": "captcha_challenge_piece",
			"id": resp["id"], "piece_png_b64": resp["piece_png_b64"],
		}
		bgData, _ := json.Marshal(bgMsg)
		pieceData, _ := json.Marshal(pieceMsg)
		select {
		case c.send <- bgData:
		case <-c.done:
			return
		default:
			return
		}
		select {
		case c.send <- pieceData:
		case <-c.done:
		default:
		}
	}

	for {
		opcode, raw, err := c.readMessage()
		if err != nil {
			return
		}
		// 单连接消息限频:正常 state 10Hz+射击远低于 60/s;超频丢弃,累计过多断开
		now := time.Now()
		msgTokens = math.Min(wsMsgBurst, msgTokens+now.Sub(lastMsgAt).Seconds()*wsMsgRatePerSec)
		lastMsgAt = now
		if msgTokens < 1 {
			rateViolations++
			if rateViolations > wsMaxRateViolations {
				s.recordEvent("", "security", "连接消息超频,已断开")
				return
			}
			continue
		}
		msgTokens--
		// 组队开局由队长连接跨连接写入会话,每轮刷新本地视图
		room, joined, captchaOK := c.session()
		if !joined && !captchaOK && now.After(joinDeadline) {
			return // 未 join/未组队超时踢掉(已过大厅滑块的组队会话不受此限)
		}
		if opcode != opText {
			invalidMsgs++
			if invalidMsgs > wsMaxInvalidMsgs {
				return
			}
			continue // 二进制帧忽略
		}
		var msg clientMsg
		if err := json.Unmarshal(raw, &msg); err != nil {
			invalidMsgs++
			if invalidMsgs > wsMaxInvalidMsgs {
				return
			}
			continue
		}
		switch msg.T {
		case "captcha_request":
			// WS 滑块通道:未 join 连接可拉挑战(仅 join 用途),刷新 join 计时
			joinDeadline = now.Add(wsJoinTimeout)
			if joined {
				continue
			}
			if msg.Purpose != "" && msg.Purpose != captchaPurposeJoin {
				sendCaptchaResult(false, "", "purpose 须为 join")
				continue
			}
			if !s.allowRate("captcha", clientIP(r), 30, 0.5) {
				sendCaptchaResult(false, "", "验证码请求过于频繁,请稍后再试")
				continue
			}
			resp, err := s.newCaptchaChallenge(captchaPurposeJoin)
			if err != nil {
				sendCaptchaResult(false, "", "验证码请求过于频繁,请稍后再试")
				continue
			}
			sendCaptchaChallenge(resp)
		case "captcha_verify":
			joinDeadline = now.Add(wsJoinTimeout)
			if joined {
				continue
			}
			if msg.CaptchaID == "" || msg.X < 0 || msg.X > 1 {
				sendCaptchaResult(false, "", "验证码参数错误")
				continue
			}
			tok, ok := s.verifyCaptcha(msg.CaptchaID, msg.X)
			if !ok {
				sendCaptchaResult(false, "", "验证码不正确或已过期,请重试")
				continue
			}
			// 本连接已过滑块:后续 join/组队直接放行;token 仍回给客户端
			// 作断线重连回退,join 携带时会烧掉防重放
			c.setCaptchaOK()
			sendCaptchaResult(true, tok, "")
		case "join":
			if joined {
				continue
			}
			// 联机无密码;必须带 purpose=join 的滑块验证 token;压力达阈值/人数达上限回 busy。
			mode, ok := normalizeMode(msg.Mode)
			if !ok {
				log.Printf("未知模式 %q,拒绝加入 (%s)", msg.Mode, r.RemoteAddr)
				sendError("bad_mode", "未知游戏模式")
				return
			}
			reqMap, ok := normalizeMap(msg.Map)
			if !ok {
				log.Printf("未知地图 %q,拒绝加入 (%s)", msg.Map, r.RemoteAddr)
				sendError("bad_map", "未知地图")
				return
			}
			// 繁忙先判(不消费验证码 token,客户端稍后可重试同一 token…
			// 但 token 5 分钟过期,重试间隔长时需重新验证)
			if pressure := s.currentPressure(s.totalPlayers()); pressure.Busy || !s.canAllocate(mode, 1) {
				log.Printf("服务器繁忙,拒绝加入 (%s, mode=%s, pressure=%.1f)", r.RemoteAddr, mode, pressure.Score)
				sendError("busy", "服务器繁忙，请稍后再试")
				return
			}
			if !captchaOK && !s.consumeCaptchaToken(msg.CaptchaToken, captchaPurposeJoin) {
				log.Printf("验证码无效,拒绝加入 (%s)", r.RemoteAddr)
				sendError("bad_captcha", "滑块验证无效或已过期，请重新验证")
				return
			}
			if captchaOK && msg.CaptchaToken != "" {
				// WS 滑块已放行本连接:烧掉随 join 带来的 token 防重放
				s.consumeCaptchaToken(msg.CaptchaToken, captchaPurposeJoin)
			}
			c.setCaptchaOK()
			// 按负载分配沙盒(同模式已有人的优先,其余最闲,满员扩容)
			sb, allocated := s.allocateRoom(mode, 1)
			if allocated == nil {
				log.Printf("无可用沙盒,拒绝连接 (%s, mode=%s)", r.RemoteAddr, mode)
				sendError("busy", "服务器繁忙，请稍后再试")
				return
			}
			room = allocated
			p := room.addPlayerMap(cleanName(msg.Name), c, reqMap)
			s.releaseReservation(sb, 1)
			if p == nil { // 竞态下房间刚满
				log.Printf("房间满员,拒绝连接 (%s, mode=%s)", r.RemoteAddr, mode)
				sendError("busy", "服务器繁忙，请稍后再试")
				return
			}
			c.setInGame(room)
			room.mu.Lock()
			welcome, _ := json.Marshal(welcomeMsg{
				T: "welcome", ID: p.ID, Name: p.Name,
				Spawn:   [3]float64{round2(p.X), eyeHeight, round2(p.Z)},
				Mode:    mode,
				Map:     room.mapID,
				Sandbox: sb.Name,
				Region:  serverRegion,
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
		case "party_create", "party_join":
			if joined {
				continue
			}
			if code, _ := c.partyRef(); code != "" {
				sendPartyError(c, "party_already", "已在队伍中，请先退出当前队伍")
				continue
			}
			mode, ok := normalizeMode(msg.Mode)
			if !ok {
				sendPartyError(c, "bad_mode", "未知游戏模式")
				continue
			}
			reqMap, ok := normalizeMap(msg.Map)
			if !ok {
				sendPartyError(c, "bad_map", "未知地图")
				continue
			}
			// 滑块只验一次:建/加队时消费 token,开局不再重复滑
			if !captchaOK {
				if msg.T == "party_join" &&
					!s.allowRate("party_join", clientIP(r), 8, 0.2) {
					// 队伍码防爆破:同 IP 尝试限频
					sendPartyError(c, "party_rate", "尝试过于频繁，请稍后再试")
					continue
				}
				if !s.consumeCaptchaToken(msg.CaptchaToken, captchaPurposeJoin) {
					sendPartyError(c, "bad_captcha", "滑块验证无效或已过期，请重新验证")
					continue
				}
				c.setCaptchaOK()
			} else if msg.T == "party_join" &&
				!s.allowRate("party_join", clientIP(r), 8, 0.2) {
				sendPartyError(c, "party_rate", "尝试过于频繁，请稍后再试")
				continue
			}
			if captchaOK && msg.CaptchaToken != "" {
				// WS 滑块已放行本连接:烧掉随组队带来的 token 防重放
				s.consumeCaptchaToken(msg.CaptchaToken, captchaPurposeJoin)
			}
			name := cleanName(msg.Name)
			if msg.T == "party_create" {
				pt, _ := s.partyCreate(c, name, mode, reqMap)
				pt.broadcastState()
			} else {
				pt, _, ecode, emsg := s.partyJoin(c, msg.Code, name)
				if pt == nil {
					sendPartyError(c, ecode, emsg)
					continue
				}
				pt.broadcastState()
			}
		case "party_ready":
			if pt, me := s.partyOf(c); pt != nil && msg.Ready != nil {
				s.partyMu.Lock()
				me.Ready = *msg.Ready || pt.LeaderID == me.ID
				pt.LastActive = time.Now()
				s.partyMu.Unlock()
				pt.broadcastState()
			}
		case "party_settings":
			// 队长在大厅改模式/地图,全队同步
			if pt, me := s.partyOf(c); pt != nil && pt.LeaderID == me.ID {
				if mode, ok := normalizeMode(msg.Mode); ok {
					if reqMap, ok2 := normalizeMap(msg.Map); ok2 {
						s.partyMu.Lock()
						pt.Mode, pt.Map = mode, reqMap
						pt.LastActive = time.Now()
						s.partyMu.Unlock()
						pt.broadcastState()
					}
				}
			}
		case "party_leave":
			if pt := s.partyRemoveMember(c); pt != nil {
				pt.broadcastState()
			}
			data, _ := json.Marshal(map[string]any{"t": "party_left"})
			select {
			case c.send <- data:
			case <-c.done:
				return
			default:
			}
		case "party_kick":
			if pt, me := s.partyOf(c); pt != nil && pt.LeaderID == me.ID {
				if target := pt.member(msg.Target); target != nil && target.ID != me.ID {
					kicked := target.conn
					if rest := s.partyRemoveMember(kicked); rest != nil {
						rest.broadcastState()
					}
					data, _ := json.Marshal(map[string]any{
						"t": "party_kicked", "message": "你已被队长移出队伍",
					})
					select {
					case kicked.send <- data:
					case <-kicked.done:
					default:
					}
				}
			}
		case "party_start":
			if joined {
				continue
			}
			mode, ok := normalizeMode(msg.Mode)
			if !ok {
				sendPartyError(c, "bad_mode", "未知游戏模式")
				continue
			}
			reqMap, ok := normalizeMap(msg.Map)
			if !ok {
				sendPartyError(c, "bad_map", "未知地图")
				continue
			}
			if ecode, emsg := s.partyStart(c, mode, reqMap); ecode != "" {
				sendPartyError(c, ecode, emsg)
			}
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
		case "eat":
			if joined && msg.FoodID != nil {
				room.handleEat(c.playerID, *msg.FoodID)
			}
		case "extract":
			if joined {
				room.handleExtract(c.playerID)
			}
		default:
			invalidMsgs++
			if invalidMsgs > wsMaxInvalidMsgs {
				return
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

	// 会话状态(组队开局由队长 goroutine 跨连接写入,故加锁):
	// room/joined 为已进入的对局房间;captchaOK 表示本连接已过滑块
	// (组队建/加队时消费一次 token,开局不再重复滑);partyCode/memberID
	// 为大厅队伍归属。
	smu       sync.Mutex
	room      *Game
	joined    bool
	captchaOK bool
	partyCode string
	memberID  int
	sessName  string
}

func (c *Conn) session() (room *Game, joined, captchaOK bool) {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.room, c.joined, c.captchaOK
}

func (c *Conn) setCaptchaOK() {
	c.smu.Lock()
	c.captchaOK = true
	c.smu.Unlock()
}

func (c *Conn) setInGame(room *Game) {
	c.smu.Lock()
	c.room = room
	c.joined = true
	c.partyCode = ""
	c.memberID = 0
	c.smu.Unlock()
}

func (c *Conn) partyRef() (string, int) {
	c.smu.Lock()
	defer c.smu.Unlock()
	return c.partyCode, c.memberID
}

func (c *Conn) setPartyRef(code string, memberID int, name string) {
	c.smu.Lock()
	c.partyCode = code
	c.memberID = memberID
	c.sessName = name
	c.smu.Unlock()
}

func (c *Conn) clearPartyRef() {
	c.smu.Lock()
	c.partyCode = ""
	c.memberID = 0
	c.smu.Unlock()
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
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       90 * time.Second,
		MaxHeaderBytes:    16 << 10,
		// 不设 WriteTimeout:35MB wasm 慢网下载不能被掐断;慢连接由并发上限兜底
	}
	log.Printf("STEEL FRONTLINE 服务端 v3.3.2 启动:监听 0.0.0.0:%d (ws 路径 /ws,健康检查 /health,协议 v%d,联机无密码+滑块验证,沙盒 %d/%d,繁忙阈值 %.0f)", port, protocolVersion, len(srv.sandboxSnapshot()), maxSandboxes, srv.busyThreshold)
	log.Printf("房间:%s / %s(5v5 先到 %d 分) / %s(波次进攻);地图 warehouse/port/mountain 空房首人定图,snapshot 10Hz;web/ 存在时托管网页版",
		modeExtraction, modeTeam5v5, targetScore, modeSurvival)
	log.Fatal(httpServer.ListenAndServe())
}
