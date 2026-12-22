package api

import (
	"encoding/json"
	"net/http"
	"slices"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"github.com/ziflex/lecho/v3"

	"xata/internal/o11y"
	"xata/openapi"
)

type Option interface {
	apply(*options)
}

type options struct {
	corsConfig        *middleware.CORSConfig
	extraAllowHeaders []string
}

type optionFunc func(*options)

func (fn optionFunc) apply(opts *options) { fn(opts) }

func WithCORS(cfg middleware.CORSConfig) Option {
	return optionFunc(func(opts *options) {
		opts.corsConfig = &cfg
	})
}

// WithAdditionalAllowHeaders allows extra CORS request headers on top of the defaults.
func WithAdditionalAllowHeaders(headers ...string) Option {
	return optionFunc(func(opts *options) {
		opts.extraAllowHeaders = append(opts.extraAllowHeaders, headers...)
	})
}

var DefaultAllowHeaders = []string{
	"Origin",
	"Content-Length",
	"Content-Type",
	"Authorization",
	"User-Agent",
	"X-Xata-Client-ID",
	"X-Xata-Session-ID",
	"X-Xata-Agent",
	"X-Features",
	"Timing-Allow-Origin",
}

func SetupRouter(o *o11y.O, with ...Option) *echo.Echo {
	const maxRequestIDSize = 100

	var opts options
	for _, opt := range with {
		opt.apply(&opts)
	}

	e := echo.New()
	// Each server a request passes through adds the address it received the
	// request from to the end of X-Forwarded-For. The client can put any value
	// at the start of the header, so read it from the end, skipping the
	// private addresses of our load balancer and pods.
	e.IPExtractor = echo.ExtractIPFromXFFHeader()
	e.Pre(middleware.RemoveTrailingSlash())

	logger := o.Logger()

	e.HideBanner = true
	e.Logger = lecho.From(logger)
	e.Validator = newEchoValidator()
	e.HTTPErrorHandler = makeHTTPErrorHandler()
	e.Use(requestIDMiddleware(echo.HeaderXRequestID, maxRequestIDSize))
	e.Use(o11y.LoggerMiddleware(&logger))
	e.Use(o11y.RecoverMiddleware(0))
	e.Use(o11y.MetricsMiddleware(o))
	e.Use(o11y.TracingMiddleware(o))
	e.Use(xataEchoMiddleware(o))

	corsConfig := middleware.DefaultCORSConfig
	corsConfig.AllowHeaders = DefaultAllowHeaders
	corsConfig.MaxAge = 7200 // 2 hours
	if opts.corsConfig != nil {
		corsConfig = *opts.corsConfig
	}
	corsConfig.AllowHeaders = append(slices.Clone(corsConfig.AllowHeaders), opts.extraAllowHeaders...)
	e.Use(middleware.CORSWithConfig(corsConfig))

	grp := e.Group("")
	grp.Use(o11y.MetricsMiddleware(o))
	grp.Use(o11y.TracingMiddleware(o))
	grp.Use(o11y.RecoverMiddleware(0))
	grp.GET("/_hello", hello)
	grp.GET("/openapi.yaml", serveOpenAPIYAML)
	grp.GET("/openapi.json", serveOpenAPIJSON)

	return e
}

// serveOpenAPIYAML serves the public OpenAPI spec as YAML
func serveOpenAPIYAML(c echo.Context) error {
	c.Response().Header().Set(echo.HeaderContentType, echo.MIMETextPlain)
	return c.String(http.StatusOK, openapi.OpenAPIYAML)
}

// serveOpenAPIJSON serves the public OpenAPI spec as JSON
func serveOpenAPIJSON(c echo.Context) error {
	c.Response().Header().Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	return c.JSON(http.StatusOK, json.RawMessage(openapi.OpenAPIJSON))
}

func hello(c echo.Context) error {
	return c.JSON(http.StatusOK, struct {
		Server  string
		Version string
	}{"Xata", "0.0.1"})
}
