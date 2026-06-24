package http

import (
	"github.com/pressly/goose/v3/database"
	"github.com/ydb-platform/ydb-go-sdk/v3/config"
)

type Handlers struct {
	store  *database.Store
	config config.Config
}
