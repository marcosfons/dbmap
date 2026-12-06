// dbmap: one command for agents and people to reach databases. See README.md.
package main

import (
	"os"

	"github.com/marcosfons/dbmap/internal/cli"
	_ "github.com/marcosfons/dbmap/internal/engine/postgres"
	_ "github.com/marcosfons/dbmap/internal/engine/sqlite"
	_ "github.com/marcosfons/dbmap/internal/engine/sqlserver"
)

func main() { os.Exit(cli.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }
