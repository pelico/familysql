package main

// live_reply 实时回复分析：无交互、机器触发的单次分析 API（如微信插件把家庭群最新对话推过来）。
// 与会话式分析的区别：
//   - 不查 events 表，facts 由调用方预取后传入（handler 保持薄）
//   - 调第一个活跃 LLM profile，结果写 analyses（mode=live_reply），同步返回 {id, output}
//   - LLM 失败/超时返回 502 JSON error，不写 analyses

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// liveAnalyzeRequest POST /api/analyze/live 请求体
type liveAnalyzeRequest struct {
	Participants []string          `json:"participants"` // 参与者名（仅拼进提示词，便于 LLM 对齐角色）
	Messages     []liveChatMessage `json:"messages" binding:"required"` // 近期对话（按时间顺序）
	Facts        []string          `json:"facts"`  // 调用方预取的长期事实行
	Meta         map[string]string `json:"meta"`   // 可选元信息（如 source、chat）
	ChatKey      string            `json:"chat_key"` // 对话唯一标识（群ID/wxid）；命中 chat_contexts 时把该对话专属背景拼进 system
}

// liveChatMessage 近期对话中的一条消息
type liveChatMessage struct {
	Who  string `json:"who"`
	Text string `json:"text"`
}

// registerLiveRoutes 注册 live_reply 相关路由（main.go 只调一行，参照 registerExtrasRoutes 的方式）
func registerLiveRoutes(r *gin.Engine) {
	// analyses 表 meta 列：给 live_reply 存调用方元信息用（幂等列迁移，列已存在时报错静默忽略）
	db.Exec(`ALTER TABLE analyses ADD COLUMN meta TEXT`)
	// chat_contexts 表：每个对话（群ID/wxid）的专属背景描述，live_reply 分析时拼进 system 提示词（幂等建表）
	db.Exec(`CREATE TABLE IF NOT EXISTS chat_contexts (
		chat_key TEXT PRIMARY KEY,
		chat_name TEXT,
		background TEXT,
		updated_at TEXT DEFAULT (datetime('now','localtime'))
	)`)
	// 对话背景 CRUD（设置页管理用）
	r.GET("/api/chat-contexts", listChatContextsHandler)
	r.POST("/api/chat-contexts", upsertChatContextHandler)
	r.DELETE("/api/chat-contexts/:chat_key", deleteChatContextHandler)
	r.POST("/api/analyze/live", liveAnalyzeHandler)
	// 旧自定义 live_reply 提示词迁移：补充【需回应/无需回应】分级标记规则（幂等：
	// 已含标记则跳过；用户手改过的内容保留原文仅追加，不覆盖）
	if custom := queryModePromptRaw("live_reply"); custom != "" && !strings.Contains(custom, "无需回应") {
		db.Exec("UPDATE mode_prompts SET prompt_text=?, updated_at=? WHERE mode=?",
			custom+"\n\n【分级标记（系统补充）】\n第一行先输出【需回应】或【无需回应】：最新一条消息有具体的事/请求/问题/情绪 → 需回应；纯寒暄、语气词、表情或明显无需回复 → 无需回应（建议段写『无』）",
			time.Now().UTC().Format(time.RFC3339), "live_reply")
	}
}

// queryModePromptRaw 读 mode_prompts 表里某 mode 的原始自定义文本；无记录返回空串
func queryModePromptRaw(mode string) string {
	var custom string
	if err := db.QueryRow("SELECT prompt_text FROM mode_prompts WHERE mode=?", mode).Scan(&custom); err != nil {
		return ""
	}
	return custom
}

// listChatContextsHandler 返回全部对话背景配置（按更新时间倒序）
func listChatContextsHandler(c *gin.Context) {
	rows, err := db.Query("SELECT chat_key, chat_name, background, updated_at FROM chat_contexts ORDER BY datetime(updated_at) DESC")
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	defer rows.Close()
	res := []map[string]interface{}{}
	for rows.Next() {
		var chatKey string
		var nameP, bgP, updatedAtP *string
		if err := rows.Scan(&chatKey, &nameP, &bgP, &updatedAtP); err != nil {
			continue
		}
		name, bg, updatedAt := "", "", ""
		if nameP != nil { name = *nameP }
		if bgP != nil { bg = *bgP }
		if updatedAtP != nil { updatedAt = *updatedAtP }
		res = append(res, map[string]interface{}{
			"chat_key": chatKey, "chat_name": name, "background": bg, "updated_at": updatedAt,
		})
	}
	c.JSON(200, res)
}

// upsertChatContextHandler 新增/更新一条对话背景（chat_key 为主键，重复即覆盖）
func upsertChatContextHandler(c *gin.Context) {
	var body struct {
		ChatKey    string `json:"chat_key" binding:"required"`
		ChatName   string `json:"chat_name"`
		Background string `json:"background"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	body.ChatKey = strings.TrimSpace(body.ChatKey)
	if body.ChatKey == "" {
		c.JSON(400, gin.H{"error": "chat_key 不能为空"})
		return
	}
	_, err := db.Exec(
		`INSERT INTO chat_contexts (chat_key, chat_name, background) VALUES (?,?,?)
		 ON CONFLICT(chat_key) DO UPDATE SET chat_name=excluded.chat_name, background=excluded.background, updated_at=datetime('now','localtime')`,
		body.ChatKey, body.ChatName, body.Background,
	)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

// deleteChatContextHandler 删除一条对话背景配置
func deleteChatContextHandler(c *gin.Context) {
	if _, err := db.Exec("DELETE FROM chat_contexts WHERE chat_key=?", c.Param("chat_key")); err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

// chatBackgroundByKey 查某对话的专属背景描述；未配置或查询失败返回空串（通用兜底，不影响原行为）
func chatBackgroundByKey(chatKey string) string {
	chatKey = strings.TrimSpace(chatKey)
	if chatKey == "" {
		return ""
	}
	var bg *string
	if err := db.QueryRow("SELECT background FROM chat_contexts WHERE chat_key=?", chatKey).Scan(&bg); err != nil {
		return ""
	}
	if bg == nil {
		return ""
	}
	return strings.TrimSpace(*bg)
}

// liveAnalyzeHandler 机器触发的实时回复分析：
// mode_prompt(live_reply) → 拼 facts 段 + 对话记录段（逐行 "who: text"）→ 调激活 LLM → 写 analyses → 返回 {id, output}
func liveAnalyzeHandler(c *gin.Context) {
	var req liveAnalyzeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(400, gin.H{"error": err.Error()})
		return
	}
	if len(req.Messages) == 0 {
		c.JSON(400, gin.H{"error": "messages 不能为空"})
		return
	}
	p, err := firstActiveProfile()
	if err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	// 拼 facts 段 + 对话记录段
	var sb strings.Builder
	if len(req.Participants) > 0 {
		fmt.Fprintf(&sb, "参与者：%s\n", strings.Join(req.Participants, ", "))
	}
	if len(req.Facts) > 0 {
		sb.WriteString("\n【长期事实库背景】\n")
		for _, f := range req.Facts {
			if line := strings.TrimSpace(f); line != "" {
				sb.WriteString(line + "\n")
			}
		}
	}
	sb.WriteString("\n【近期对话记录（按时间顺序）】\n")
	for _, m := range req.Messages {
		fmt.Fprintf(&sb, "%s: %s\n", strings.TrimSpace(m.Who), strings.TrimSpace(m.Text))
	}
	// system：mode 提示词 + （chat_key 命中 chat_contexts 时的）对话专属背景；未命中保持通用提示词
	systemPrompt := getEffectiveModePrompt("live_reply")
	if bg := chatBackgroundByKey(req.ChatKey); bg != "" {
		systemPrompt += "\n\n【本对话专属背景】\n" + bg
	}
	msgs := []APIMessage{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: sb.String()},
	}
	output, err := callLLMByProfile(p, msgs)
	if err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	// 写 analyses：mode=live_reply；participants/meta 序列化进 meta 列（表里没有专用 meta 字段）
	res, err := db.Exec(
		"INSERT INTO analyses (agent_used, output, mode, prompt_version, meta) VALUES (?,?,?,?,?)",
		fmt.Sprintf("live:%s(%s)", p.Name, p.Model), output, "live_reply", promptVersion, nullStr(liveMetaJSON(req)),
	)
	if err != nil {
		c.JSON(500, gin.H{"error": err.Error()})
		return
	}
	id, _ := res.LastInsertId()
	// 异步推钉钉：分析完成即推送（通知模块未配置时静默跳过，失败只记日志不阻塞响应）
	go func(reqCopy liveAnalyzeRequest, outputCopy string) {
		if err := pushLiveAnalysis(reqCopy, outputCopy); err != nil {
			fmt.Printf("[notify] live_reply 分析推送失败: %v\n", err)
		}
	}(req, output)
	c.JSON(200, gin.H{"id": id, "output": output})
}

// liveMetaJSON 把 participants + meta 序列化为 JSON（都为空时返回空串，由 nullStr 转 NULL）
func liveMetaJSON(req liveAnalyzeRequest) string {
	if len(req.Participants) == 0 && len(req.Meta) == 0 {
		return ""
	}
	buf, _ := json.Marshal(map[string]interface{}{
		"participants": req.Participants,
		"meta":         req.Meta,
	})
	return string(buf)
}

// firstActiveProfile 取第一个活跃 LLM profile（供机器触发的单次分析复用）。
// 没有活跃 profile 时回退环境变量 LLM_API_BASE / LLM_API_KEY / LLM_MODEL（与会话分析同样的降级方式）。
func firstActiveProfile() (LLMProfile, error) {
	profiles, err := listActiveProfiles()
	if err != nil {
		return LLMProfile{}, err
	}
	if len(profiles) > 0 {
		return profiles[0], nil
	}
	envBase := getEnv("LLM_API_BASE", "")
	envKey := getEnv("LLM_API_KEY", "")
	envModel := getEnv("LLM_MODEL", "")
	if envBase != "" && envKey != "" && envModel != "" {
		return LLMProfile{ID: 0, Name: "(默认)", APIBase: envBase, APIKey: envKey, Model: envModel, IsActive: 1}, nil
	}
	return LLMProfile{}, fmt.Errorf("没有可用的 LLM 配置：请先在「AI 分析-模型配置」里新增并激活，或配置环境变量 LLM_API_BASE / LLM_API_KEY / LLM_MODEL")
}
