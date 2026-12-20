package exhentai

import (
	"log"
	"net/http"
	"net/url"
	"os"

	"github.com/Hana-ame/api-pack/internal/exhentai/common"
	middleware "github.com/Hana-ame/api-pack/pkg/ginutil/middleware"
	tools "github.com/Hana-ame/api-pack/pkg/utils"
	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
)

const (
	TargetHost = common.TargetHost

	// NextEndpoint /endpoint 对外通告的下一可用入口, 换域名时只改这一行
	// 返回 200 + text/plain, body 就是这个域名（不带 scheme）
	NextEndpoint = "ex.4545810.xyz"
)

// 保留包内引用以兼容现有测试 exhentai_test.go
var stripCloudflareBeacon = common.StripCloudflareBeacon

type ProxyHandler struct {
	*IPRotator
	defaultCookie string
}

func ExhProxy(rotator *IPRotator, addr string) {
	godotenv.Load(".env")

	p := &ProxyHandler{
		IPRotator:     rotator,
		defaultCookie: os.Getenv("EXHENTAI_PROXY_COOKIE"),
	}

	// 保留 gin.Default() 日志行为
	r := gin.Default()

	r.Use(middleware.CORSMiddleware())
	r.Use(middleware.ProxyMiddleware())

	common.RegisterCommonRoutes(r, p.mainProxyHandler, p.handleAPI)

	// 下一可用入口: 纯文本返回, 供客户端在当前域名不可用时切换
	// 注册在 r 上而不是 NoRoute, 因此不受 accessControlMiddleware 的 GeoIP/白名单拦截
	r.GET("/endpoint", func(c *gin.Context) {
		c.Header("Content-Type", "text/plain; charset=utf-8")
		c.Header("Cache-Control", "no-store, no-cache, must-revalidate")
		c.String(http.StatusOK, NextEndpoint)
	})

	r.NoRoute(common.AccessControlMiddleware(common.AccessControlOptions{
		AllowEndpoint:      true,
		AllowToplist:       false,
		SkipGeoIPForStatic: true,
	}), p.mainProxyHandler)

	if err := common.ListenAndServe(addr, r); err != nil {
		log.Printf("exhentai server stopped: %v", err)
	}
}

func (p *ProxyHandler) mainProxyHandler(c *gin.Context) {
	if common.ServeLocalAsset(c, "./exhentai") {
		return
	}
	p.doProxy(c, "https://"+TargetHost+c.Request.URL.String())
}

func (p *ProxyHandler) doProxy(c *gin.Context, targetURL string) {
	reqHeader := common.PrepareHeaders(c, p.defaultCookie, true, "")

	resp, err := p.FetchWithRetry(c.Request.Method, targetURL, reqHeader, c.Request.Body)
	if err != nil {
		tools.AbortWithError(c, http.StatusBadGateway, err)
		return
	}
	defer resp.Body.Close()

	u, _ := url.Parse(targetURL)
	targetPath := targetURL
	if u != nil {
		targetPath = u.Path
	}

	common.WriteModifiedResponse(c, resp, targetPath, "proxy")
}

func (p *ProxyHandler) handleAPI(c *gin.Context) {
	p.doProxy(c, "https://s.exhentai.org/api.php")
}
