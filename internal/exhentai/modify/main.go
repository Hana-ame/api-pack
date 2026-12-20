package modify

import (
	"crypto/tls"
	"net/http"
	"time"

	myfetch "github.com/Hana-ame/api-pack/pkg/fetch/v2"
	"github.com/joho/godotenv"
)

var defaultClient = &myfetch.Client{
	Client: &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			ForceAttemptHTTP2: true,
			TLSClientConfig: &tls.Config{
				ClientSessionCache: tls.NewLRUClientSessionCache(64),
			},
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 100,
			IdleConnTimeout:     90 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
			ReadBufferSize:      32 * 1024,
			WriteBufferSize:     32 * 1024,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	},
}

func Run(addr string) {
	if addr == "" {
		return
	}
	godotenv.Load(".env")

	ExhProxy(defaultClient, addr)
}
