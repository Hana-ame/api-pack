package modify

import (
	"log"
	"net/http"
	"os"

	"github.com/Hana-ame/api-pack/internal/exhentai/common"
	myfetch "github.com/Hana-ame/api-pack/pkg/fetch/v2"
	middleware "github.com/Hana-ame/api-pack/pkg/ginutil/middleware"
	tools "github.com/Hana-ame/api-pack/pkg/utils"
	"github.com/gin-gonic/gin"
	"github.com/joho/godotenv"
)

const TargetHost = common.TargetHost

// 保留包内引用以兼容现有测试 modify/exhentai_test.go
var stripCloudflareBeacon = common.StripCloudflareBeacon

type ProxyHandler struct {
	client        *myfetch.Client
	endpoint      string
	defaultCookie string
	psk           string
}

func ExhProxy(client *myfetch.Client, addr string) {
	godotenv.Load(".env")

	p := &ProxyHandler{
		client:        client,
		endpoint:      tools.Or(os.Getenv("EXHENTAI_ENDPOINT"), TargetHost),
		defaultCookie: os.Getenv("EXHENTAI_PROXY_COOKIE"),
		psk:           os.Getenv("EXHENTAI_PSK"),
	}

	// 保留 gin.Default() 日志行为
	r := gin.Default()

	r.Use(middleware.CORSMiddleware())
	r.Use(middleware.ProxyMiddleware())

	common.RegisterCommonRoutes(r, p.mainProxyHandler, p.handleAPI)

	r.NoRoute(common.AccessControlMiddleware(common.AccessControlOptions{
		AllowEndpoint:      false,
		AllowToplist:       true,
		SkipGeoIPForStatic: true,
	}), p.mainProxyHandler)

	if err := common.ListenAndServe(addr, r); err != nil {
		log.Printf("exhentai modify server stopped: %v", err)
	}
}

func (p *ProxyHandler) mainProxyHandler(c *gin.Context) {
	if common.ServeLocalAsset(c, "./exhentai") {
		return
	}
	p.doProxy(c)
}

func (p *ProxyHandler) doProxy(c *gin.Context) {
	targetURL := "https://" + p.endpoint + c.Request.URL.String()

	reqHeader := common.PrepareHeaders(c, p.defaultCookie, true, p.psk)

	resp, err := p.client.Fetch(c.Request.Method, targetURL, reqHeader, c.Request.Body)
	if err != nil {
		tools.AbortWithError(c, http.StatusBadGateway, err)
		return
	}
	defer resp.Body.Close()

	common.WriteModifiedResponse(c, resp, c.Request.URL.Path, "proxy-modify")
}

func (p *ProxyHandler) handleAPI(c *gin.Context) {
	p.doProxy(c)
}
