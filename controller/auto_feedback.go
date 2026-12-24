package controller

import (
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

type autoFeedbackSubmitRequest struct {
	Code    string   `json:"c"`
	Rating  int      `json:"v"`
	Tags    []string `json:"tags"`
	Comment string   `json:"comment"`
}

type autoFeedbackPageData struct {
	Found         bool
	Code          string
	InitialRating int
	LatestRating  int
	LatestTags    []string
	LatestComment string
	AutoSubmit    bool
}

var autoFeedbackPageTmpl = template.Must(template.New("auto_feedback").Parse(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex,nofollow">
<title>智能路由效果反馈</title>
<style>
  :root{--bg:#f8fafc;--card:#ffffff;--fg:#0f172a;--muted:#64748b;--border:#e2e8f0;--ok:#16a34a;--bad:#dc2626;--accent:#2563eb;}
  @media (prefers-color-scheme:dark){:root{--bg:#0b1120;--card:#111827;--fg:#f1f5f9;--muted:#94a3b8;--border:#1f2937;--ok:#22c55e;--bad:#f87171;--accent:#3b82f6;}}
  *{box-sizing:border-box}
  body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;background:var(--bg);color:var(--fg);font-family:-apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,"PingFang SC","Microsoft YaHei",sans-serif;padding:16px}
  .card{width:100%;max-width:440px;background:var(--card);border:1px solid var(--border);border-radius:14px;padding:24px;box-shadow:0 8px 28px rgba(15,23,42,.08)}
  h1{margin:0 0 6px;font-size:18px;font-weight:600}
  .sub{margin:0 0 18px;color:var(--muted);font-size:13px;line-height:1.5}
  .status{padding:10px 12px;border-radius:10px;font-size:13px;margin-bottom:16px;border:1px solid var(--border);background:rgba(148,163,184,.08)}
  .status.ok{border-color:rgba(22,163,74,.35);background:rgba(22,163,74,.08);color:var(--ok)}
  .status.err{border-color:rgba(220,38,38,.35);background:rgba(220,38,38,.08);color:var(--bad)}
  .ratings{display:grid;grid-template-columns:1fr 1fr;gap:10px;margin-bottom:16px}
  .rate-btn{cursor:pointer;padding:11px 12px;border-radius:10px;border:1px solid var(--border);background:transparent;color:var(--fg);font-size:14px;font-weight:500;transition:.15s}
  .rate-btn:hover{border-color:var(--accent)}
  .rate-btn.active-up{border-color:var(--ok);background:rgba(22,163,74,.12);color:var(--ok)}
  .rate-btn.active-down{border-color:var(--bad);background:rgba(220,38,38,.12);color:var(--bad)}
  .label{font-size:12px;color:var(--muted);margin:0 0 8px}
  .chips{display:flex;flex-wrap:wrap;gap:8px;margin-bottom:14px}
  .chip{cursor:pointer;padding:6px 11px;border-radius:999px;border:1px solid var(--border);background:transparent;color:var(--fg);font-size:12px;transition:.15s}
  .chip.selected{border-color:var(--accent);background:rgba(37,99,235,.14);color:var(--accent);font-weight:500}
  textarea{width:100%;min-height:68px;resize:vertical;padding:10px;border-radius:10px;border:1px solid var(--border);background:transparent;color:var(--fg);font-size:13px;font-family:inherit;margin-bottom:14px}
  .submit{width:100%;cursor:pointer;padding:10px 14px;border:none;border-radius:10px;background:var(--accent);color:#fff;font-size:14px;font-weight:500}
  .submit:disabled{opacity:.55;cursor:not-allowed}
</style>
</head>
<body>
<div class="card">
{{if not .Found}}
  <h1>反馈链接已失效</h1>
  <p class="sub">该反馈链接不存在或已超过 7 天有效期，可直接关闭此页面。</p>
{{else}}
  <h1>智能路由效果反馈</h1>
  <p class="sub">您的评价仅用于优化自动选路模型质量，可随时修改或补充具体原因后关闭页面。</p>
  <div id="status" class="status">正在确认反馈…</div>
  <div class="ratings">
    <button type="button" class="rate-btn" id="btn-up" data-v="1">👍 满意</button>
    <button type="button" class="rate-btn" id="btn-down" data-v="-1">👎 不佳</button>
  </div>
  <p class="label">可选原因标签（点选即可补充）</p>
  <div class="chips" id="chips"></div>
  <textarea id="comment" maxlength="500" placeholder="还有其他想补充的体验问题？（选填）"></textarea>
  <button type="button" class="submit" id="save-btn">保存补充反馈</button>
  <script>
  (function(){
    var code = {{.Code}};
    var rating = {{.InitialRating}};
    var latestRating = {{.LatestRating}};
    var autoSubmit = {{.AutoSubmit}};
    var selectedTags = new Set({{.LatestTags}});
    var commentEl = document.getElementById('comment');
    commentEl.value = {{.LatestComment}};
    var statusEl = document.getElementById('status');
    var chipsEl = document.getElementById('chips');
    var btnUp = document.getElementById('btn-up');
    var btnDown = document.getElementById('btn-down');
    var saveBtn = document.getElementById('save-btn');
    var TAG_PRESETS = {
      "1": [["accurate","回答准确"],["fast","速度很快"],["code_good","代码可用"],["good_value","性价比高"]],
      "-1": [["slow","响应太慢"],["wrong_answer","回答不准确"],["code_error","代码有误"],["off_topic","理解偏题"],["underpowered","不该降级模型"]]
    };

    function setStatus(text, cls){
      statusEl.textContent = text;
      statusEl.className = 'status' + (cls ? ' ' + cls : '');
    }
    function render(){
      btnUp.className = 'rate-btn' + (rating === 1 ? ' active-up' : '');
      btnDown.className = 'rate-btn' + (rating === -1 ? ' active-down' : '');
      chipsEl.innerHTML = '';
      var presets = TAG_PRESETS[String(rating)] || TAG_PRESETS["-1"];
      presets.forEach(function(item){
        var b = document.createElement('button');
        b.type = 'button';
        b.className = 'chip' + (selectedTags.has(item[0]) ? ' selected' : '');
        b.textContent = item[1];
        b.onclick = function(){
          if(selectedTags.has(item[0])) selectedTags.delete(item[0]); else selectedTags.add(item[0]);
          render();
        };
        chipsEl.appendChild(b);
      });
    }
    function submit(silentPrompt){
      if(rating !== 1 && rating !== -1){
        setStatus('请先选择「满意」或「不佳」', 'err');
        return;
      }
      saveBtn.disabled = true;
      fetch('/api/f', {
        method: 'POST',
        headers: {'Content-Type': 'application/json'},
        body: JSON.stringify({c: code, v: rating, tags: Array.from(selectedTags), comment: commentEl.value.trim()})
      }).then(function(r){ return r.json(); }).then(function(res){
        saveBtn.disabled = false;
        if(res && res.success){
          latestRating = rating;
          var label = rating === 1 ? '👍 满意' : '👎 不佳';
          setStatus(silentPrompt ? ('已记录您的反馈：' + label + '（可直接关闭页面，或下方补充原因）') : ('已更新您的反馈：' + label + '，感谢支持！'), 'ok');
        } else {
          setStatus((res && res.message) || '提交失败，请稍后重试', 'err');
        }
      }).catch(function(){
        saveBtn.disabled = false;
        setStatus('网络异常，请点击下方按钮重试', 'err');
      });
    }

    btnUp.onclick = function(){ if(rating !== 1){ selectedTags.clear(); } rating = 1; render(); submit(false); };
    btnDown.onclick = function(){ if(rating !== -1){ selectedTags.clear(); } rating = -1; render(); submit(false); };
    saveBtn.onclick = function(){ submit(false); };

    if(rating !== 1 && rating !== -1 && (latestRating === 1 || latestRating === -1)){
      rating = latestRating;
    }
    render();

    function triggerWhenVisible(){
      if(!autoSubmit || (rating !== 1 && rating !== -1)){
        if(latestRating === 1 || latestRating === -1){
          setStatus('当前已记录评价：' + (latestRating === 1 ? '👍 满意' : '👎 不佳') + '，可随时修改', 'ok');
        } else {
          setStatus('请选择本次回答体验', '');
        }
        return;
      }
      if(document.visibilityState === 'visible'){
        submit(true);
      } else {
        document.addEventListener('visibilitychange', function onVis(){
          if(document.visibilityState === 'visible'){
            document.removeEventListener('visibilitychange', onVis);
            submit(true);
          }
        });
      }
    }
    triggerWhenVisible();
  })();
  </script>
{{end}}
</div>
</body>
</html>`))

// GetAutoRouteFeedbackPage 响应 GET /api/f?c=<code>&v=1|-1，返回零依赖内联 HTML 微页。
// GET 本身不写库（防止聊天客户端/安全网关 Link Preview 爬虫预抓取误触），由真实浏览器可见态 JS 自动 POST 确认。
func GetAutoRouteFeedbackPage(c *gin.Context) {
	c.Header("X-Robots-Tag", "noindex, nofollow")
	c.Header("Content-Type", "text/html; charset=utf-8")

	code := strings.TrimSpace(c.Query("c"))
	rec, found := service.LookupAutoFeedbackRecord(code)
	if !found {
		c.Status(http.StatusNotFound)
		_ = autoFeedbackPageTmpl.Execute(c.Writer, autoFeedbackPageData{Found: false})
		return
	}

	initialRating := 0
	if rawV := strings.TrimSpace(c.Query("v")); rawV != "" {
		if parsed, err := strconv.Atoi(rawV); err == nil && (parsed == model.AutoRouteFeedbackRatingUp || parsed == model.AutoRouteFeedbackRatingDown) {
			initialRating = parsed
		}
	}
	autoSubmit := initialRating == model.AutoRouteFeedbackRatingUp || initialRating == model.AutoRouteFeedbackRatingDown
	if initialRating == 0 {
		initialRating = rec.LatestRating
	}
	tags := rec.LatestTags
	if tags == nil {
		tags = []string{}
	}
	c.Status(http.StatusOK)
	if err := autoFeedbackPageTmpl.Execute(c.Writer, autoFeedbackPageData{
		Found:         true,
		Code:          code,
		InitialRating: initialRating,
		LatestRating:  rec.LatestRating,
		LatestTags:    tags,
		LatestComment: rec.LatestComment,
		AutoSubmit:    autoSubmit,
	}); err != nil {
		common.SysError(common.LogText("failed to render auto route feedback page: %v", err))
	}
}

// PostAutoRouteFeedback 响应 POST /api/f，校验短码并落库、更新会话账本及异步回流给策略服务。
func PostAutoRouteFeedback(c *gin.Context) {
	var req autoFeedbackSubmitRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	if req.Code == "" {
		req.Code = strings.TrimSpace(c.Query("c"))
	}
	rec, err := service.SubmitAutoFeedback(req.Code, req.Rating, req.Tags, req.Comment)
	if err != nil {
		switch {
		case errors.Is(err, service.ErrAutoFeedbackNotFound):
			c.JSON(http.StatusNotFound, gin.H{"success": false, "message": "Feedback link expired or not found"})
		case errors.Is(err, service.ErrAutoFeedbackInvalid):
			c.JSON(http.StatusBadRequest, gin.H{"success": false, "message": "Invalid feedback rating"})
		default:
			common.ApiError(c, err)
		}
		return
	}
	common.ApiSuccess(c, gin.H{
		"rating":       rec.LatestRating,
		"tags":         rec.LatestTags,
		"comment":      rec.LatestComment,
		"submitted_at": rec.SubmittedAt,
	})
}
