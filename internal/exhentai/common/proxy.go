package common

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	myfetch "github.com/Hana-ame/api-pack/pkg/fetch/v2"
	tools "github.com/Hana-ame/api-pack/pkg/utils"
	"github.com/antchfx/htmlquery"
	"github.com/gin-gonic/gin"
)

const TargetHost = "exhentai.org"

// 仅保留必须使用正则的路径与内容规则；纯前缀路径改用 strings.HasPrefix
var (
	reImage    = regexp.MustCompile(`^/s/[0-9a-f]+/\d+-\d+`)
	reGallery  = regexp.MustCompile(`^/g/\d+/[0-9a-f]+(/.*)?`)
	reTorrents = regexp.MustCompile(`u\.value=\d+`)
)

// O(1) 白名单查找表，替代每次请求的 slices.Contains 线性扫描
var (
	categoryWhitelist = map[string]struct{}{
		"/doujinshi": {}, "/manga": {}, "/artistcg": {}, "/gamecg": {}, "/non-h": {},
		"/imageset": {}, "/cosplay": {}, "/asianporn": {}, "/misc": {}, "/western": {},
	}
	systemPathWhitelist = map[string]struct{}{
		"/": {}, "/sw.js": {}, "/favicon.ico": {}, "/manifest.json": {},
		"/logo192.png": {}, "/failed.html": {}, "/popular": {}, "/watched": {},
	}
	basePHPWhitelist = map[string]struct{}{
		"/gallerytorrents.php": {}, "/favorites.php": {}, "/torrents.php": {},
		"/gallerypopups.php": {}, "/api.php": {}, "/uconfig.php": {}, "/archiver.php": {},
	}
	staticExactPaths = map[string]struct{}{
		"/favicon.ico": {}, "/manifest.json": {}, "/logo192.png": {}, "/failed.html": {},
	}
	// Hop-by-Hop 响应头不应在 HTTP/2 上游与 HTTP/1.1 下游之间透传
	hopByHopHeaders = map[string]struct{}{
		"Connection":          {},
		"Keep-Alive":          {},
		"Proxy-Authenticate":  {},
		"Proxy-Authorization": {},
		"Proxy-Connection":    {},
		"Te":                  {},
		"Trailers":            {},
		"Transfer-Encoding":   {},
		"Upgrade":             {},
	}
)

// 预分配包级字节常量，避免每次 HTML 改写重复 string -> []byte 分配
var (
	httpsPrefix   = []byte("https://")
	exOrigin      = []byte("https://exhentai.org")
	sExOrigin     = []byte("https://s.exhentai.org")
	ehgtOrigin    = []byte("https://ehgt.org")
	ehgtAPIURL    = []byte("https://ehgt.org/api.php")
	apiPHPSuffix  = []byte("/api.php")
	headStartTag  = []byte("<head>")
	headInjection = []byte(
		`<script> window.onbeforeinstallprompt = (e) => e.preventDefault(); if ('serviceWorker' in navigator) { window.addEventListener('load', () => { navigator.serviceWorker.register('/sw.js'); }); } </script>` +
			`<meta name="referrer" content="no-referrer">` +
			`<script src="/exhentai/ex.js" defer></script>`,
	)
	uValueMarker  = []byte("u.value=")
	uValueReplace = []byte("u.value=114514")
	beaconMarker  = []byte("static.cloudflareinsights.com/beacon.min.js")
	scriptOpen    = []byte("<script")
	scriptClose   = []byte("</script>")
)

// 复用读写缓冲区，降低高并发 HTML 改写与流式拷贝时的 GC 压力
var (
	bufPool = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, 64*1024))
		},
	}
	copyBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, 32*1024)
			return &b
		},
	}
)

func getBuf() *bytes.Buffer {
	b := bufPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

func putBuf(b *bytes.Buffer) {
	if b.Cap() <= 2*1024*1024 {
		b.Reset()
		bufPool.Put(b)
	}
}

// ListenAndServe 替代裸 r.Run(addr)，对齐 Nginx 60s keepalive 并防慢连接堆积
func ListenAndServe(addr string, handler http.Handler) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       65 * time.Second,
	}
	return srv.ListenAndServe()
}

// AccessControlOptions 控制 exhentai 与 modify 之间访问控制细微差异
type AccessControlOptions struct {
	AllowEndpoint      bool // 是否把 /endpoint 列入系统路径白名单
	AllowToplist       bool // 是否放行 /toplist.php
	SkipGeoIPForStatic bool // 静态资源是否跳过 GeoIP 拦截
}

// AccessControlMiddleware 供 exhentai 与 modify 共用的访问控制中间件
func AccessControlMiddleware(opts AccessControlOptions) gin.HandlerFunc {
	return func(c *gin.Context) {
		path := strings.ToLower(c.Request.URL.Path)

		// 只禁止 /g/ 开头的非 GET 请求
		if strings.HasPrefix(path, "/g/") && c.Request.Method != http.MethodGet {
			c.Redirect(http.StatusFound, "https://810114.xyz")
			c.Abort()
			return
		}

		// --- A. 白名单放行逻辑 ---
		isWhite := false
		if _, ok := systemPathWhitelist[path]; ok {
			isWhite = true
		} else if opts.AllowEndpoint && path == "/endpoint" {
			isWhite = true
		} else if _, ok := categoryWhitelist[path]; ok {
			isWhite = true
		} else if strings.HasSuffix(path, ".php") {
			isWhite = true
		} else if strings.HasPrefix(path, "/uploader/") ||
			strings.HasPrefix(path, "/tag/") ||
			strings.HasPrefix(path, "/z/") ||
			strings.HasPrefix(path, "/img/") ||
			strings.HasPrefix(path, "/torrent/") ||
			strings.HasPrefix(path, "/exhentai/") ||
			strings.HasPrefix(path, "/static/") ||
			reImage.MatchString(path) ||
			reGallery.MatchString(path) {
			isWhite = true
		}

		// --- B. 拦截逻辑 ---
		if !isWhite && c.Query("redirect_to") == "" {
			c.Redirect(http.StatusFound, "https://810114.xyz")
			c.Abort()
			return
		}

		// --- C. 基础路径遍历防护（仅在 RawPath 含 '%' 时才做转义检查，省掉常规请求分配） ---
		if strings.Contains(path, "/../") ||
			(strings.IndexByte(c.Request.URL.RawPath, '%') != -1 &&
				strings.Contains(strings.ToLower(c.Request.URL.EscapedPath()), "%2e")) {
			c.Redirect(http.StatusFound, "https://810114.xyz")
			c.Abort()
			return
		}

		// --- D. PHP 细化过滤 ---
		if strings.HasSuffix(path, ".php") {
			_, ok := basePHPWhitelist[path]
			if !ok && !(opts.AllowToplist && path == "/toplist.php") {
				c.Redirect(http.StatusFound, "https://810114.xyz")
				c.Abort()
				return
			}
		}

		// --- E. GeoIP 屏蔽 ---
		skipGeo := false
		if opts.SkipGeoIPForStatic {
			if strings.HasPrefix(path, "/img/") ||
				strings.HasPrefix(path, "/exhentai/") ||
				strings.HasPrefix(path, "/static/") {
				skipGeo = true
			} else if _, ok := staticExactPaths[path]; ok {
				skipGeo = true
			}
		}
		if !skipGeo && c.Query("redirect_to") != "image" {
			country := c.GetHeader("Cf-Ipcountry")
			// 使用规范大小写 Header 名，避免每请求 CanonicalMIMEHeaderKey 分配
			acceptLang := strings.ToLower(c.GetHeader("Accept-Language"))
			if country != "CN" && !strings.Contains(acceptLang, "zh") {
				c.Redirect(http.StatusFound, "https://chatto.moonchan.xyz")
				c.Abort()
				return
			}
		}

		c.Next()
	}
}

// RegisterCommonRoutes 注册三个 exhentai 变体共用的特殊与静态路由
func RegisterCommonRoutes(r *gin.Engine, mainProxyHandler gin.HandlerFunc, handleAPI gin.HandlerFunc) {
	special := r.Group("/")
	{
		special.GET("/api/*any", func(c *gin.Context) { c.AbortWithStatus(http.StatusGone) })
		special.GET("/archiver.php", func(c *gin.Context) {
			if c.GetHeader("X-Cookie") != "" {
				mainProxyHandler(c)
			} else {
				c.Redirect(http.StatusMovedPermanently, "https://exhentai.org"+c.Request.URL.String())
			}
		})
		special.GET("/uconfig.php", HandleUConfig)
		special.POST("/api.php", handleAPI)
		special.GET("/image/*any", HandleImageLegacy)
		special.GET("/fullimg/*any", func(c *gin.Context) {
			if c.GetHeader("X-Cookie") != "" {
				mainProxyHandler(c)
			} else {
				c.Redirect(http.StatusFound, "https://exhentai.org"+c.Request.URL.String())
			}
		})
	}

	r.GET("/sw.js", func(c *gin.Context) {
		c.Header("Content-Type", "application/javascript")
		c.Header("Cache-Control", "public, max-age=0, s-maxage=86400")
		c.File("./exhentai/sw.js")
	})
	r.GET("/failed.html", func(c *gin.Context) {
		c.Header("Content-Type", "text/html")
		c.Header("Cache-Control", "no-cache, no-store, must-revalidate")
		c.File("./exhentai/failed.html")
	})
}

// HandleUConfig 返回本地 settings.html（修复原先未 Close 文件句柄的问题）
func HandleUConfig(c *gin.Context) {
	file, err := os.Open("./exhentai/settings.html")
	if tools.AbortWithError(c, http.StatusInternalServerError, err) {
		return
	}
	defer file.Close()

	fileInfo, err := file.Stat()
	if tools.AbortWithError(c, http.StatusInternalServerError, err) {
		return
	}

	headers := map[string]string{
		"Cache-Control": "public, max-age=604800",
		"X-From":        ".",
	}
	c.DataFromReader(http.StatusOK, fileInfo.Size(), "text/html; charset=utf-8", file, headers)
	c.Abort()
}

func HandleImageLegacy(c *gin.Context) {
	path := strings.TrimPrefix(c.Request.URL.String(), "/image")
	u, _ := url.Parse(path)
	q := u.Query()
	q.Set("redirect_to", "image")
	u.RawQuery = q.Encode()
	c.Redirect(http.StatusMovedPermanently, u.String())
	c.Abort()
}

// ServeLocalAsset 处理 /exhentai/* 本地静态资源，返回 true 表示已处理
func ServeLocalAsset(c *gin.Context, assetsRoot string) bool {
	path := c.Request.URL.Path
	if !strings.HasPrefix(path, "/exhentai/") {
		return false
	}

	subPath := strings.TrimPrefix(path, "/exhentai/")
	finalPath := filepath.Join(assetsRoot, subPath)

	rel, err := filepath.Rel(assetsRoot, finalPath)
	if err != nil || strings.HasPrefix(rel, "..") {
		c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{"error": "非法路径访问"})
		return true
	}

	fi, err := os.Stat(finalPath)
	if err != nil {
		c.AbortWithStatus(http.StatusNotFound)
		return true
	}
	if fi.IsDir() {
		c.AbortWithStatus(http.StatusForbidden)
		return true
	}

	c.Header("Cache-Control", "public, max-age=86400")
	c.File(finalPath)
	return true
}

// PrepareHeaders 构造发往上游的请求头。
// defaultCookie 由调用方在启动时缓存，避免每请求调 os.Getenv。
// forceGzip 为 true 时强制 Accept-Encoding: gzip，避免上游返回 br/zstd 造成 Go 端高 CPU 解压。
func PrepareHeaders(c *gin.Context, defaultCookie string, forceGzip bool, extraPSK string) http.Header {
	h := c.Request.Header.Clone()

	cookie := c.GetHeader("X-Cookie")
	if cookie == "" {
		cookie = defaultCookie
	}
	h.Set("Cookie", cookie)

	if strings.HasPrefix(c.Request.URL.Path, "/s/") {
		h.Set("User-Agent", strings.Replace(h.Get("User-Agent"), "Mobile", "Myfetch", 1))
	}

	if ref := c.Request.Referer(); ref != "" {
		if refURL, err := url.Parse(ref); err == nil && refURL.Host != "" {
			refURL.Scheme = "https"
			refURL.Host = TargetHost
			h.Set("Referer", refURL.String())
		} else {
			h.Set("Referer", "https://exhentai.org/")
		}
	} else {
		h.Set("Referer", "https://exhentai.org/")
	}

	h.Set("Origin", "https://exhentai.org")

	if forceGzip {
		h.Set("Accept-Encoding", "gzip")
	}
	if extraPSK != "" {
		h.Set("X-PSK", extraPSK)
	}

	return h
}

func IsHTMLContentType(ct string) bool {
	if ct == "" {
		return false
	}
	return strings.Contains(strings.ToLower(ct), "text/html")
}

// StreamBody 使用 sync.Pool 复用的 32KB 缓冲流式写出响应体，避免 c.DataFromReader 每次分配 32KB 切片
func StreamBody(c *gin.Context, resp *http.Response, xProxyValue string) {
	CopyHeaders(c, resp.Header)
	if enc := resp.Header.Get("Content-Encoding"); enc != "" {
		c.Writer.Header().Set("Content-Encoding", enc)
	}
	if resp.ContentLength >= 0 {
		c.Writer.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	if xProxyValue != "" {
		c.Writer.Header().Set("X-Proxy", xProxyValue)
	}
	c.Status(resp.StatusCode)

	bufPtr := copyBufPool.Get().(*[]byte)
	_, _ = io.CopyBuffer(c.Writer, resp.Body, *bufPtr)
	copyBufPool.Put(bufPtr)
}

// WriteModifiedResponse 供 exhentai 与 modify 共用的响应写出逻辑：
// 非 HTML 及特殊路径直接流式透传（零解压、零 ReadAll、零 32KB 缓冲分配）；HTML 走复用缓冲单趟替换。
func WriteModifiedResponse(c *gin.Context, resp *http.Response, targetPath, xProxyValue string) {
	ct := resp.Header.Get("Content-Type")

	// 1. 非 HTML（图片、字体、静态资源、301/302/304 空体等）及特殊路径直接流式透传
	if !IsHTMLContentType(ct) ||
		strings.HasPrefix(targetPath, "/torrent/") ||
		strings.HasPrefix(targetPath, "/z/") ||
		strings.HasPrefix(targetPath, "/api.php") {
		StreamBody(c, resp, xProxyValue)
		return
	}

	// 2. HTML 响应：使用带池化回收的 ReadCloser 解压
	body, err := myfetch.ResponseToReadCloser(resp)
	if err != nil {
		tools.AbortWithError(c, http.StatusServiceUnavailable, err)
		return
	}
	defer body.Close()

	rawBuf := getBuf()
	defer putBuf(rawBuf)
	if _, err := rawBuf.ReadFrom(body); err != nil || rawBuf.Len() == 0 {
		CopyHeaders(c, resp.Header)
		c.Writer.Header().Del("Content-Encoding")
		c.Status(resp.StatusCode)
		return
	}

	bodyData := rawBuf.Bytes()

	// 3. 处理 redirect_to 逻辑
	if HandleSpecialRedirects(c, bodyData) {
		return
	}

	// 4. 单趟改写 HTML 到复用缓冲
	outBuf := getBuf()
	defer putBuf(outBuf)
	finalData := transformContentInto(outBuf, bodyData)

	CopyHeaders(c, resp.Header)
	c.Writer.Header().Del("Content-Encoding")
	c.Writer.Header().Del("Content-Length")
	c.Writer.Header().Set("Content-Length", strconv.Itoa(len(finalData)))
	if c.Writer.Header().Get("Content-Type") == "" {
		c.Writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	}

	c.Status(resp.StatusCode)
	_, _ = c.Writer.Write(finalData)
}

// StripCloudflareBeacon 去除 Cloudflare Insights beacon 脚本。
// 先用 SIMD bytes.Contains 短路，命中时用字节扫描定位 <script>...</script> 避免正则回溯。
func StripCloudflareBeacon(input []byte) []byte {
	if !bytes.Contains(input, beaconMarker) {
		return input
	}

	out := make([]byte, 0, len(input))
	pos := 0
	for {
		rel := bytes.Index(input[pos:], beaconMarker)
		if rel == -1 {
			out = append(out, input[pos:]...)
			break
		}
		markerPos := pos + rel

		scriptStart := lastIndexFold(input[pos:markerPos], scriptOpen)
		if scriptStart == -1 {
			out = append(out, input[pos:markerPos+len(beaconMarker)]...)
			pos = markerPos + len(beaconMarker)
			continue
		}
		scriptStart += pos

		if bytes.IndexByte(input[scriptStart:markerPos], '>') != -1 {
			out = append(out, input[pos:markerPos+len(beaconMarker)]...)
			pos = markerPos + len(beaconMarker)
			continue
		}

		closeRel := indexFold(input[markerPos:], scriptClose)
		if closeRel == -1 {
			out = append(out, input[pos:]...)
			break
		}
		scriptEnd := markerPos + closeRel + len(scriptClose)

		out = append(out, input[pos:scriptStart]...)
		pos = scriptEnd
	}
	return out
}

func indexFold(haystack, lowerNeedle []byte) int {
	n := len(lowerNeedle)
	if n == 0 || len(haystack) < n {
		return -1
	}
	firstLower := lowerNeedle[0]
	for i := 0; i <= len(haystack)-n; i++ {
		b := haystack[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != firstLower {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			c := haystack[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func lastIndexFold(haystack, lowerNeedle []byte) int {
	n := len(lowerNeedle)
	if n == 0 || len(haystack) < n {
		return -1
	}
	firstLower := lowerNeedle[0]
	for i := len(haystack) - n; i >= 0; i-- {
		b := haystack[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		if b != firstLower {
			continue
		}
		match := true
		for j := 1; j < n; j++ {
			c := haystack[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != lowerNeedle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// replaceURLsInto 使用 SIMD 加速的 bytes.Index 定位 "https://"，在一趟内完成全部域名替换
func replaceURLsInto(dst *bytes.Buffer, src []byte, apiReplaced *bool) {
	pos := 0
	for pos < len(src) {
		idx := bytes.Index(src[pos:], httpsPrefix)
		if idx == -1 {
			dst.Write(src[pos:])
			return
		}
		matchStart := pos + idx
		dst.Write(src[pos:matchStart])

		rem := src[matchStart:]
		switch {
		case bytes.HasPrefix(rem, exOrigin):
			pos = matchStart + len(exOrigin)
		case bytes.HasPrefix(rem, sExOrigin):
			after := rem[len(sExOrigin):]
			if !*apiReplaced && bytes.HasPrefix(after, apiPHPSuffix) {
				dst.Write(apiPHPSuffix)
				*apiReplaced = true
				pos = matchStart + len(sExOrigin) + len(apiPHPSuffix)
			} else {
				dst.Write(ehgtOrigin)
				pos = matchStart + len(sExOrigin)
			}
		case !*apiReplaced && bytes.HasPrefix(rem, ehgtAPIURL):
			dst.Write(apiPHPSuffix)
			*apiReplaced = true
			pos = matchStart + len(ehgtAPIURL)
		default:
			dst.Write(httpsPrefix)
			pos = matchStart + len(httpsPrefix)
		}
	}
}

// TransformContent 供外部/测试直接调用的 HTML 改写函数
func TransformContent(data []byte) []byte {
	var buf bytes.Buffer
	return transformContentInto(&buf, data)
}

func transformContentInto(dst *bytes.Buffer, data []byte) []byte {
	headIdx := bytes.Index(data, headStartTag)
	if headIdx == -1 {
		return data
	}

	dst.Grow(len(data) + len(headInjection))
	headEnd := headIdx + len(headStartTag)
	apiReplaced := false

	replaceURLsInto(dst, data[:headEnd], &apiReplaced)
	dst.Write(headInjection)
	replaceURLsInto(dst, data[headEnd:], &apiReplaced)

	res := dst.Bytes()
	if bytes.Contains(res, uValueMarker) {
		res = reTorrents.ReplaceAll(res, uValueReplace)
	}
	if bytes.Contains(res, beaconMarker) {
		res = StripCloudflareBeacon(res)
	}
	return res
}

func HandleSpecialRedirects(c *gin.Context, data []byte) bool {
	redir := c.Query("redirect_to")
	if redir == "" {
		return false
	}

	doc, _ := htmlquery.Parse(bytes.NewReader(data))
	if doc == nil {
		return false
	}

	switch redir {
	case "image":
		if img, err := FindOneAndSelectAttr(doc, "//img[@id='img']", "src"); err == nil {
			c.Redirect(http.StatusFound, img)
			return true
		}
	case "cover":
		hrefs := FindAll(doc, "//a", "href")
		for _, h := range hrefs {
			if strings.HasPrefix(h, "/s/") {
				c.Redirect(http.StatusMovedPermanently, h+"?redirect_to=image")
				return true
			}
		}
	}
	return false
}

func CopyHeaders(c *gin.Context, h http.Header) {
	dst := c.Writer.Header()
	for k, vs := range h {
		if k == "Content-Length" || k == "Content-Encoding" {
			continue
		}
		if _, isHop := hopByHopHeaders[k]; isHop {
			continue
		}
		if k == "Content-Disposition" {
			for _, v := range vs {
				dst.Add(k, FixContentDisposition(v))
			}
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func FixContentDisposition(header string) string {
	if idx := strings.Index(header, "filename="); idx != -1 {
		filenamePart := header[idx+9:]
		if strings.HasPrefix(filenamePart, "\"") {
			filenamePart = filenamePart[1:]
			if endIdx := strings.Index(filenamePart, "\""); endIdx != -1 {
				filenamePart = filenamePart[:endIdx]
			}
		}

		raw, err := url.QueryUnescape(filenamePart)
		if err != nil {
			raw = filenamePart
		}

		cleaned := sanitizeRawFilename([]byte(raw))
		return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`,
			url.PathEscape(string(cleaned)),
			url.PathEscape(string(cleaned)))
	}
	return header
}

func sanitizeRawFilename(raw []byte) []byte {
	var b bytes.Buffer
	b.Grow(len(raw))
	for _, c := range raw {
		switch {
		case c == 0:
		case c < 0x20:
			b.WriteByte(' ')
		case c == 0x7F:
		case c == '/' || c == '\\' || c == ':' || c == '*' || c == '?' || c == '"' || c == '<' || c == '>' || c == '|':
			b.WriteByte(' ')
		default:
			b.WriteByte(c)
		}
	}
	return bytes.TrimSpace(b.Bytes())
}
