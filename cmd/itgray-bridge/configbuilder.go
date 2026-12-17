package main

import (
	"github.com/itg-team/itg-ray/internal/connectplan"
	"github.com/itg-team/itg-ray/internal/geo"
	"github.com/itg-team/itg-ray/internal/routebind"
	"github.com/itg-team/itg-ray/internal/rules"
)

const (
	defaultXrayPort = connectplan.DefaultXrayPort
	defaultTunName  = connectplan.DefaultTunName
)

var lookupServerIPv4 = connectplan.ResolvePeer

func connectionBuilder(dataDir, configPath string, store *rules.Store, geoMgr *geo.Manager, issues *routebind.Issues) connectplan.Builder {
	return connectplan.Builder{
		DataDir: dataDir, ConfigPath: configPath, Store: store, Geo: geoMgr, Issues: issues,
		TunName: defaultTunName, XrayPort: defaultXrayPort, Clash: true, Lookup: lookupServerIPv4,
	}
}
