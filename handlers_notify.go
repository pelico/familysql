package main

// 钉钉通知出口 + 每周家庭动态摘要。
// 环境变量：
//   - FAMILYSQL_NOTIFY_WEBHOOK：钉钉机器人 webhook，未配置则整个通知模块静默不启动
//   - FAMILYSQL_NOTIFY_SECRET：加签密钥（可空）
//   - FAMILYSQL_DIGEST_HOUR：每周摘要触发小时（本地时间，默认 20）
//
// 定时逻辑：goroutine 每分钟检查一次本地时间，周一且小时==DIGEST_HOUR 且今天没发过（内存标记）→ 触发 digest。
// digest 流程：查最近 7 天 events → mode_prompt(weekly_digest) 调 LLM → 写 analyses → 推钉钉 markdown。
// 任何失败只记日志，绝不 panic。

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// 通知模块配置（进程启动时读一次，与 appToken 同样的方式）
var (
	notifyWebhook    = getEnv("FAMILYSQL_NOTIFY_WEBHOOK", "")
	notifySecret     = getEnv("FAMILYSQL_NOTIFY_SECRET", "")
	notifyDigestHour = getEnv("FAMILYSQL_DIGEST_HOUR", "20")
)

// registerNotifyRoutes 注册钉钉通知相关路由（main.go 只调一行）
func registerNotifyRoutes(r *gin.Engine) {
	r.POST("/api/notify/test", notifyTestHandler)
	r.POST("/api/notify/digest", notifyDigestHandler)
}

// livePushTimes live_reply 推送滑动窗口限流（钉钉机器人上限 20 条/分钟，留余量）
var (
	livePushTimes   []time.Time
	livePushSaveMu  sync.Mutex
)

// pushLiveAnalysis live_reply 分析完成后的钉钉推送：
// 通知未配置时静默返回（此时调用方——微信桥——只投递不推送的形态）；
// 带滑动窗口限流，防止消息风暴触发钉钉机器人频控。
func pushLiveAnalysis(req liveAnalyzeRequest, output string) error {
	if notifyWebhook == "" {
		return nil
	}
	livePushSaveMu.Lock()
	now := time.Now()
	kept := livePushTimes[:0]
	for _, t := range livePushTimes {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	livePushTimes = kept
	if len(livePushTimes) >= 18 {
		livePushSaveMu.Unlock()
		return fmt.Errorf("钉钉推送限流（>=18 条/分钟），本次分析已入库但推送丢弃")
	}
	livePushTimes = append(livePushTimes, now)
	livePushSaveMu.Unlock()

	// 组装推送文本：会话名 + 最新一条消息引用 + 分析输出
	text := output
	if len(req.Messages) > 0 {
		last := req.Messages[len(req.Messages)-1]
		text = fmt.Sprintf("> %s：%s\n\n%s", strings.TrimSpace(last.Who), strings.TrimSpace(last.Text), output)
	}
	if req.Meta != nil {
		if chat := req.Meta["chat"]; chat != "" {
			text = fmt.Sprintf("**会话：%s**\n\n%s", chat, text)
		}
	}
	return sendDingTalkMarkdown("💬 微信消息分析", text)
}

// notifyTestHandler 发一条 markdown 测试消息到钉钉，验证通知通道是否正常
func notifyTestHandler(c *gin.Context) {
	if notifyWebhook == "" {
		c.JSON(400, gin.H{"error": "FAMILYSQL_NOTIFY_WEBHOOK 未配置"})
		return
	}
	if err := sendDingTalkMarkdown("familysql 通知测试", "### 通知测试\n\n这是 familysql 发出的测试消息，收到即表示钉钉通知通道正常。"); err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true})
}

// notifyDigestHandler 手动触发一次每周摘要（方便测试），复用 runWeeklyDigest
func notifyDigestHandler(c *gin.Context) {
	if notifyWebhook == "" {
		c.JSON(400, gin.H{"error": "FAMILYSQL_NOTIFY_WEBHOOK 未配置"})
		return
	}
	output, err := runWeeklyDigest()
	if err != nil {
		c.JSON(502, gin.H{"error": err.Error()})
		return
	}
	c.JSON(200, gin.H{"ok": true, "output": output})
}

// startWeeklyDigestScheduler 启动每周摘要定时检查（每分钟一次）。
// FAMILYSQL_NOTIFY_WEBHOOK 未配置时整个通知模块静默不启动。
func startWeeklyDigestScheduler() {
	if notifyWebhook == "" {
		return
	}
	hour, err := strconv.Atoi(strings.TrimSpace(notifyDigestHour))
	if err != nil || hour < 0 || hour > 23 {
		hour = 20
	}
	go func() {
		sentDate := "" // 内存标记：今天是否已发过
		for {
			now := time.Now()
			today := now.Format("2006-01-02")
			if now.Weekday() == time.Monday && now.Hour() == hour && sentDate != today {
				// 先标记再触发：失败只记日志，避免同一小时内每分钟重试
				sentDate = today
				if _, err := runWeeklyDigest(); err != nil {
					fmt.Printf("[notify] 每周家庭动态摘要触发失败：%v\n", err)
				}
			}
			time.Sleep(time.Minute)
		}
	}()
}

// runWeeklyDigest 生成并发送每周家庭动态摘要：
// 查最近 7 天 events（status 任意，按时间倒序）→ mode_prompt(weekly_digest) 调 LLM →
// 写 analyses（mode=weekly_digest）→ 推钉钉 markdown。返回 LLM 输出文本。
func runWeeklyDigest() (string, error) {
	if notifyWebhook == "" {
		return "", fmt.Errorf("FAMILYSQL_NOTIFY_WEBHOOK 未配置")
	}
	// 1. 查最近 7 天事件（status 任意，按时间倒序，限 200 条兜底）
	rows, err := db.Query(
		`SELECT timestamp, people, tags, severity_self, valence, content FROM events
		 WHERE datetime(timestamp) >= datetime('now', '-7 days')
		 ORDER BY datetime(timestamp) DESC LIMIT 200`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var sb strings.Builder
	cnt := 0
	for rows.Next() {
		var ts, content string
		var peopleP, tagsP, valP *string
		var sev int
		if err := rows.Scan(&ts, &peopleP, &tagsP, &sev, &valP, &content); err != nil {
			continue
		}
		people, tags, val := "", "", ""
		if peopleP != nil { people = *peopleP }
		if tagsP != nil { tags = *tagsP }
		if valP != nil { val = *valP }
		cnt++
		fmt.Fprintf(&sb, "- [%s] 人物=%s 标签=%s 性质=%s 严重度=%d\n  %s\n",
			ts, emptyIf(people, "(未填)"), emptyIf(tags, "(无)"), valenceLabel(val), sev, strings.TrimSpace(content))
	}
	if cnt == 0 {
		sb.WriteString("（本周暂无事件记录）")
	}
	userContent := "以下是最近 7 天的家庭事件记录：\n\n" + sb.String()

	// 2. 调 LLM 生成周报
	p, err := firstActiveProfile()
	if err != nil {
		return "", err
	}
	msgs := []APIMessage{
		{Role: "system", Content: getEffectiveModePrompt("weekly_digest")},
		{Role: "user", Content: userContent},
	}
	output, err := callLLMByProfile(p, msgs)
	if err != nil {
		return "", err
	}

	// 3. 写 analyses（mode=weekly_digest）
	if _, err := db.Exec(
		"INSERT INTO analyses (agent_used, output, mode, prompt_version) VALUES (?,?,?,?)",
		fmt.Sprintf("weekly_digest:%s(%s)", p.Name, p.Model), output, "weekly_digest", promptVersion,
	); err != nil {
		return "", fmt.Errorf("周报写入 analyses 失败: %w", err)
	}

	// 4. 推钉钉 markdown
	if err := sendDingTalkMarkdown("家庭动态周报", output); err != nil {
		return output, fmt.Errorf("周报已生成并写入 analyses，但钉钉推送失败: %w", err)
	}
	return output, nil
}

// sendDingTalkMarkdown 推送 markdown 消息到钉钉机器人。
// 配置了 FAMILYSQL_NOTIFY_SECRET 时走标准加签：timestamp+"\n"+secret 的 HmacSHA256 → base64 → urlencode。
func sendDingTalkMarkdown(title, text string) error {
	if notifyWebhook == "" {
		return fmt.Errorf("FAMILYSQL_NOTIFY_WEBHOOK 未配置")
	}
	webhook := notifyWebhook
	if notifySecret != "" {
		ts := time.Now().UnixMilli()
		webhook = fmt.Sprintf("%s&timestamp=%d&sign=%s", notifyWebhook, ts, dingTalkSign(ts, notifySecret))
	}
	body := map[string]interface{}{
		"msgtype": "markdown",
		"markdown": map[string]string{"title": title, "text": text},
	}
	buf, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", webhook, bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("钉钉 webhook 调用失败: %w", err)
	}
	defer resp.Body.Close()
	var parsed struct {
		Errcode int    `json:"errcode"`
		Errmsg  string `json:"errmsg"`
	}
	json.NewDecoder(resp.Body).Decode(&parsed)
	if parsed.Errcode != 0 {
		return fmt.Errorf("钉钉返回错误 %d: %s", parsed.Errcode, parsed.Errmsg)
	}
	return nil
}

// dingTalkSign 钉钉标准加签：HmacSHA256(key=secret, msg=timestamp+"\n"+secret) → base64 → urlencode
func dingTalkSign(timestamp int64, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(fmt.Sprintf("%d\n%s", timestamp, secret)))
	return url.QueryEscape(base64.StdEncoding.EncodeToString(mac.Sum(nil)))
}
