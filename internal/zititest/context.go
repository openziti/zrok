// Package zititest provides an in-process stand-in for an OpenZiti context, so the zrok proxy frontends can be
// exercised against local fixtures without an OpenZiti controller or router.
//
// a service registered with AddService resolves through GetService and RefreshService with the given zrok proxy
// configuration, and dialing it opens a TCP connection to the given local address. every other ziti.Context method
// panics, because the embedded interface is nil.
package zititest

import (
	"net"
	"sync"
	"time"

	"github.com/openziti/edge-api/rest_model"
	"github.com/openziti/sdk-golang/ziti"
	"github.com/openziti/sdk-golang/ziti/edge"
	"github.com/openziti/zrok/v2/sdk/golang/sdk"
)

type Context struct {
	ziti.Context

	mutex    sync.Mutex
	services map[string]*rest_model.ServiceDetail
	targets  map[string]string
	dials    []string
}

func NewContext() *Context {
	return &Context{
		services: make(map[string]*rest_model.ServiceDetail),
		targets:  make(map[string]string),
	}
}

// AddService registers service name with proxyConfig as its zrok proxy configuration. dialing the service connects
// to the TCP address addr.
func (c *Context) AddService(name string, proxyConfig map[string]interface{}, addr string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	svcName := name
	c.services[name] = &rest_model.ServiceDetail{
		Name:   &svcName,
		Config: map[string]map[string]interface{}{sdk.ZrokProxyConfig: proxyConfig},
	}
	c.targets[name] = addr
}

// Dials returns the service names dialed so far, in order.
func (c *Context) Dials() []string {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	return append([]string(nil), c.dials...)
}

func (c *Context) GetService(name string) (*rest_model.ServiceDetail, bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	svc, found := c.services[name]
	return svc, found
}

// RefreshService answers like the SDK does for a service the identity cannot see: no service and no error.
func (c *Context) RefreshService(name string) (*rest_model.ServiceDetail, error) {
	svc, _ := c.GetService(name)
	return svc, nil
}

func (c *Context) DialWithOptions(name string, _ *ziti.DialOptions) (edge.Conn, error) {
	c.mutex.Lock()
	c.dials = append(c.dials, name)
	addr, found := c.targets[name]
	c.mutex.Unlock()
	if !found {
		return nil, &net.OpError{Op: "dial", Net: "ziti", Err: errServiceNotFound(name)}
	}
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		return nil, err
	}
	return &conn{tcp: nc.(*net.TCPConn)}, nil
}

type errServiceNotFound string

func (e errServiceNotFound) Error() string {
	return "service '" + string(e) + "' not found"
}

// conn carries a loopback TCP connection where the SDK would return an edge connection. it implements the net.Conn
// methods and CloseWrite; the edge-specific methods panic, because the embedded interface is nil.
type conn struct {
	edge.Conn
	tcp *net.TCPConn
}

func (c *conn) Read(b []byte) (int, error)         { return c.tcp.Read(b) }
func (c *conn) Write(b []byte) (int, error)        { return c.tcp.Write(b) }
func (c *conn) Close() error                       { return c.tcp.Close() }
func (c *conn) CloseWrite() error                  { return c.tcp.CloseWrite() }
func (c *conn) LocalAddr() net.Addr                { return c.tcp.LocalAddr() }
func (c *conn) RemoteAddr() net.Addr               { return c.tcp.RemoteAddr() }
func (c *conn) SetDeadline(t time.Time) error      { return c.tcp.SetDeadline(t) }
func (c *conn) SetReadDeadline(t time.Time) error  { return c.tcp.SetReadDeadline(t) }
func (c *conn) SetWriteDeadline(t time.Time) error { return c.tcp.SetWriteDeadline(t) }
