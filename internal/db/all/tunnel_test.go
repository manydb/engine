package all

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/bigquery"
	_ "manydb/internal/db/dynamodb"
	_ "manydb/internal/db/snowflake"
)

// Through a tunnel the engines that speak HTTP ask for their own server, not for the proxy of the environment.
func TestTunnelIgnoresTheEnvironmentsProxy(t *testing.T) {
	def := http.DefaultTransport.(*http.Transport)
	old := def.Proxy
	def.Proxy = func(*http.Request) (*url.URL, error) { return url.Parse("http://proxy.example:3128") }
	defer func() { def.Proxy = old }()
	for driver, c := range map[string]config.Connection{
		config.BigQuery:  {Host: "warehouse.example", Port: 9050, Database: "p", Password: "tok"},
		config.Snowflake: {Host: "http://warehouse.example:9050", Database: "D", Password: "tok"},
		config.DynamoDB:  {Host: "http://warehouse.example:9050", Database: "us-east-1", User: "a", Password: "b"},
	} {
		c.Name, c.Driver = driver, driver
		asked := make(chan string, 100)
		dial := func(_ context.Context, _, addr string) (net.Conn, error) {
			select {
			case asked <- addr:
			default:
			}
			return nil, errors.New("no route")
		}
		d, err := db.Lookup(driver)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		s, err := d.Open(ctx, c, dial)
		if err == nil {
			s.Exec(ctx, "SELECT 1", 1)
			s.Close()
		}
		cancel()
		select {
		case addr := <-asked:
			if addr != "warehouse.example:9050" {
				t.Errorf("%s: connected to %s", driver, addr)
			}
		default:
			t.Errorf("%s: never dialled: %v", driver, err)
		}
	}
	tr := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if db.DialFunc(nil).Use(tr); tr.Proxy == nil {
		t.Error("without a tunnel the proxy stays")
	}
}
