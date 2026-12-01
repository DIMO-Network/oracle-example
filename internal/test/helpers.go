package test

import (
	"context"
	"database/sql"
	"fmt"
	"github.com/DIMO-Network/oracle-example/internal/config"
	"github.com/DIMO-Network/shared/pkg/db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/gofiber/fiber/v2"
	"github.com/golang-jwt/jwt/v5"
	"github.com/moby/moby/api/types/network"
	"github.com/pkg/errors"
	"github.com/pressly/goose/v3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const testDbName = "oracle_example"

// StartContainerDatabase starts postgres container with default test settings, and migrates the db. Caller must terminate container.
func StartContainerDatabase(ctx context.Context, t *testing.T, migrationsDirRelPath string) (db.Store, testcontainers.Container, config.Settings) {
	pgContainer, settings := StartEmptyContainerDatabase(ctx, t)
	mappedPort := settings.DB.Port

	pdb := db.NewDbConnectionForTest(ctx, &settings.DB, false)
	for !pdb.IsReady() {
		time.Sleep(500 * time.Millisecond)
	}
	// can't connect to db, dsn=user=postgres password=postgres dbname=ingest_compass_iot host=localhost port=49395 sslmode=disable search_path=ingest_compass_iot, err=EOF
	// error happens when calling here
	_, err := pdb.DBS().Writer.Exec(fmt.Sprintf(`
		grant usage on schema public to public;
		grant create on schema public to public;
		CREATE SCHEMA IF NOT EXISTS %s;
		ALTER USER postgres SET search_path = %s, public;
		SET search_path = %s, public;
		`, testDbName, testDbName, testDbName))
	if err != nil {
		return handleContainerStartErr(ctx, errors.Wrapf(err, "failed to apply schema. session: %s, port: %s",
			pgContainer.SessionID(), mappedPort), pgContainer, settings, t)
	}
	// add truncate tables func
	_, err = pdb.DBS().Writer.Exec(fmt.Sprintf(`
CREATE OR REPLACE FUNCTION truncate_tables() RETURNS void AS $$
DECLARE
    statements CURSOR FOR
        SELECT tablename FROM pg_tables
        WHERE schemaname = '%s' and tablename != 'migrations';
BEGIN
    FOR stmt IN statements LOOP
        EXECUTE 'TRUNCATE TABLE ' || quote_ident(stmt.tablename) || ' CASCADE;';
    END LOOP;
END;
$$ LANGUAGE plpgsql;
`, testDbName))
	if err != nil {
		return handleContainerStartErr(ctx, errors.Wrap(err, "failed to create truncate func"), pgContainer, settings, t)
	}

	goose.SetTableName(testDbName + ".migrations")
	if err := goose.RunContext(ctx, "up", pdb.DBS().Writer.DB, migrationsDirRelPath); err != nil {
		return handleContainerStartErr(ctx, errors.Wrap(err, "failed to apply goose migrations for test"), pgContainer, settings, t)
	}

	return pdb, pgContainer, settings
}

// StartEmptyContainerDatabase starts postgres container with default test settings
// and nothing in it, and returns its settings. Caller must terminate container.
func StartEmptyContainerDatabase(ctx context.Context, t *testing.T) (testcontainers.Container, config.Settings) {
	settings := GetTestDbSettings()
	pgPort := "5432/tcp"
	dbURL := func(_ string, port network.Port) string {
		return fmt.Sprintf("postgres://%s:%s@localhost:%d/%s?sslmode=disable", settings.DB.User, settings.DB.Password, port.Num(), settings.DB.Name)
	}
	cr := testcontainers.ContainerRequest{
		Image:        "postgres:16.6-alpine",
		Env:          map[string]string{"POSTGRES_USER": settings.DB.User, "POSTGRES_PASSWORD": settings.DB.Password, "POSTGRES_DB": settings.DB.Name},
		ExposedPorts: []string{pgPort},
		Cmd:          []string{"postgres", "-c", "fsync=off"},
		WaitingFor:   wait.ForSQL(pgPort, "postgres", dbURL),
	}

	pgContainer, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: cr,
		Started:          true,
	})
	if err != nil {
		_, c, _ := handleContainerStartErr(ctx, err, pgContainer, settings, t)
		return c, settings
	}
	mappedPort, err := pgContainer.MappedPort(ctx, pgPort)
	if err != nil {
		_, c, _ := handleContainerStartErr(ctx, errors.Wrap(err, "failed to get container external port"), pgContainer, settings, t)
		return c, settings
	}
	fmt.Printf("postgres container session %s ready and running at port: %s \n", pgContainer.SessionID(), mappedPort)
	//defer pgContainer.Terminate(ctx) // this should be done by the caller

	settings.DB.Port = mappedPort.Port()

	return pgContainer, settings
}

func handleContainerStartErr(ctx context.Context, err error, container testcontainers.Container, settings config.Settings, t *testing.T) (db.Store, testcontainers.Container, config.Settings) {
	if err != nil {
		fmt.Println("start container error: " + err.Error())
		if container != nil {
			container.Terminate(ctx) //nolint
		}
		t.Fatal(err)
	}
	return db.Store{}, container, settings
}

// GetTestDbSettings builds test db config.settings object
func GetTestDbSettings() config.Settings {
	dbSettings := db.Settings{
		Name:               testDbName,
		Host:               "localhost",
		Port:               "6669",
		User:               "postgres",
		Password:           "postgres",
		MaxOpenConnections: 5,
		MaxIdleConnections: 5,
	}
	settings := config.Settings{
		LogLevel: "info",
		DB:       dbSettings,
	}
	return settings
}

// TruncateTables truncates tables for the test db, useful to run as teardown at end of each DB dependent test.
func TruncateTables(db *sql.DB, t *testing.T) {
	_, err := db.Exec(`SELECT truncate_tables();`)
	if err != nil {
		fmt.Println("truncating tables failed.")
		t.Fatal(err)
	}
}

// AuthInjectorTestHandler injects fake jwt with sub, and with an address, the
// wallet the access middleware puts in the context.
func AuthInjectorTestHandler(userID string, userEthAddr *common.Address) fiber.Handler {
	return func(c *fiber.Ctx) error {
		claims := jwt.MapClaims{
			"sub": userID,
			"nbf": time.Now().Unix(),
		}
		if userEthAddr != nil {
			claims["ethereum_address"] = userEthAddr.Hex()
			c.Locals("wallet", *userEthAddr)
		}
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)

		c.Locals("user", token)
		return c.Next()
	}
}

// BuildRequest builds a JSON test request. It sets a Host header, which fasthttp
// requires and http.NewRequest leaves out for a relative URL.
func BuildRequest(method, url, body string) *http.Request {
	req := httptest.NewRequest(
		method,
		url,
		strings.NewReader(body),
	)
	req.Header.Set("Content-Type", "application/json")

	return req
}
