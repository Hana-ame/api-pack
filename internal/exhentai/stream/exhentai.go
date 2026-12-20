package stream

import (
	"log"
	"net/http"
	"os"

	"github.com/Hana-ame/api-pack/internal/exhentai/common"
	middleware "github.com/Hana-ame/api-pack/pkg/ginutil/middleware"
	tools "github.com/Hana-ame/api-pack/pkg/utils"
	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
)

const TargetHost = common.TargetHost

// 保留包内引用以兼容现有测试 stream/exhentai_test.go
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

	r := gin.New()

	r.Use(middleware.CORSMiddleware())
	r.Use(middleware.ProxyMiddleware())

	common.RegisterCommonRoutes(r, p.mainProxyHandler, p.handleAPI)

	r.NoRoute(p.accessControlMiddleware(), p.mainProxyHandler)

	if err := common.ListenAndServe(addr, r); err != nil {
		log.Printf("exhentai stream server stopped: %v", err)
	}
}

func (p *ProxyHandler) accessControlMiddleware() gin.HandlerFunc {
	expectedPSK := os.Getenv("EXHENTAI_PSK")

	return func(c *gin.Context) {
		if expectedPSK == "" || c.GetHeader("X-PSK") == expectedPSK {
			c.Next()
			return
		}
		c.Redirect(http.StatusFound, "https://810114.xyz")
		c.Abort()
	}
}

func (p *ProxyHandler) mainProxyHandler(c *gin.Context) {
	if common.ServeLocalAsset(c, "./exhentai") {
		return
	}
	p.doProxy(c, "https://"+TargetHost+c.Request.URL.String())
}

// 核心转发逻辑 - 使用池化 32KB 缓冲直接流式返回，不做任何 body 解压与修改
func (p *ProxyHandler) doProxy(c *gin.Context, targetURL string) {
	reqHeader := common.PrepareHeaders(c, p.defaultCookie, false, "")

	resp, err := p.FetchWithRetry(c.Request.Method, targetURL, reqHeader, c.Request.Body)
	if err != nil {
		tools.AbortWithError(c, http.StatusBadGateway, err)
		return
	}
	defer resp.Body.Close()

	common.StreamBody(c, resp, "")
}

func (p *ProxyHandler) handleAPI(c *gin.Context) {
	p.doProxy(c, "https://s.exhentai.org/api.php")
}
