package exhentai

import (
	"log"
	"os"

	"github.com/Hana-ame/api-pack/internal/exhentai/common"
	myfetch "github.com/Hana-ame/api-pack/pkg/fetch/v2"
	"github.com/joho/godotenv"
)

type IPRotator = common.IPRotator

const (
	DefaultRotationThreshold = common.DefaultRotationThreshold
	DefaultCleanupDelay      = common.DefaultCleanupDelay
	DefaultPoolSize          = common.DefaultPoolSize
)

func NewIPRotator(manager *myfetch.Manager, poolSize int, backupIP string) (*IPRotator, error) {
	return common.NewIPRotator(manager, common.RotatorOptions{
		PoolSize:        poolSize,
		BackupIP:        backupIP,
		WarmupOnPrepare: true,
		WarmupOnRetry:   true,
	})
}

func Run(addr string) {
	if addr == "" {
		return
	}
	godotenv.Load(".env")

	manager, err := myfetch.NewManager(os.Getenv("IPV6_IFACE"), os.Getenv("IPV6_PREFIX"))
	if err != nil {
		log.Fatalf("Failed to create manager: %v", err)
	}

	rotator, err := NewIPRotator(manager, -1, os.Getenv("EX_BACKUP_IP"))
	if err != nil {
		log.Fatalf("Failed to create IP rotator: %v", err)
	}

	ExhProxy(rotator, addr)
}
