package server

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mellowdrifter/rpkirtr2/api/v1"
	"github.com/mellowdrifter/rpkirtr2/internal/config"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/reflection"
)

type Server struct {
	// large fields first
	listener net.Listener
	logger   *zap.SugaredLogger
	cfg      *config.Config

	clients    map[string]*Client
	urls       []string
	aspaURLs   []string
	cache      *cache
	httpClient *http.Client

	// sync types next
	wg        sync.WaitGroup
	clientsMu sync.RWMutex

	// smaller fields last
	shuttingDown atomic.Bool
	stopOnce     sync.Once
	stopErr      error
	grpcServer   *grpc.Server
	metricsSrv   *metricsServer

	stateMu     sync.Mutex
	upstreamsMu sync.RWMutex
	upstreams   map[upstreamKey]*UpstreamStatus

	cancelBackground context.CancelFunc
}

type upstreamKey struct {
	kind string
	url  string
}

type UpstreamStatus struct {
	LastFetchSuccess bool
	LastFetchTime    time.Time
	ErrorMessage     string
}

// New creates a new Server instance
func New(cfg *config.Config, logger *zap.SugaredLogger) *Server {
	return &Server{
		logger:   logger,
		cfg:      cfg,
		clients:  make(map[string]*Client),
		urls:     cfg.RPKIURLs,
		aspaURLs: cfg.ASPAURLs,
		cache:    newCache(),
		wg:       sync.WaitGroup{},
		httpClient: &http.Client{
			Timeout: 5 * time.Minute,
			Transport: &http.Transport{
				Proxy: http.ProxyFromEnvironment,
				DialContext: (&net.Dialer{
					Timeout:   30 * time.Second,
					KeepAlive: 30 * time.Second,
				}).DialContext,
				ForceAttemptHTTP2:     true,
				MaxIdleConns:          100,
				IdleConnTimeout:       90 * time.Second,
				TLSHandshakeTimeout:   30 * time.Second,
				ExpectContinueTimeout: 1 * time.Second,
				ResponseHeaderTimeout: 30 * time.Second,
			},
		},
		upstreams: make(map[upstreamKey]*UpstreamStatus),
	}
}

// Start begins listening and accepting client connections
func (s *Server) Start() error {
	ctx := context.Background()

	// Load initial ROAs and ASPAs before listening
	roas, err := s.loadROAs(ctx)
	if err != nil {
		return fmt.Errorf("failed to load initial ROAs: %w", err)
	}
	aspas, err := s.loadASPAs(ctx)
	if err != nil {
		s.logger.Warnf("failed to load initial ASPAs: %v", err)
	}

	s.lock()
	s.cache.replaceRoas(roas)
	s.cache.replaceAspas(aspas)
	s.unlock()
	s.logger.Infof("Loaded %d initial ROAs and %d initial ASPAs", s.cache.count(), len(aspas))

	l, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on %s: %w", s.cfg.ListenAddr, err)
	}

	// Start gRPC server
	grpcListener, err := net.Listen("tcp", s.cfg.GRPCAddr)
	if err != nil {
		return fmt.Errorf("failed to listen on gRPC address %s: %w", s.cfg.GRPCAddr, err)
	}
	s.grpcServer = grpc.NewServer()
	rpkirtripb.RegisterRPKIRTRServiceServer(s.grpcServer, &grpcServer{srv: s})
	reflection.Register(s.grpcServer)

	go func() {
		s.logger.Infof("gRPC Stats API listening on %s", s.cfg.GRPCAddr)
		if err := s.grpcServer.Serve(grpcListener); err != nil && !s.shuttingDown.Load() {
			s.logger.Errorf("gRPC server error: %v", err)
		}
	}()

	s.startMetricsServer()

	return s.ServeListener(l)
}

// ServeListener starts the server using the provided listener.
func (s *Server) ServeListener(l net.Listener) error {
	s.stateMu.Lock()
	if s.shuttingDown.Load() {
		s.stateMu.Unlock()
		_ = l.Close()
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancelBackground = cancel
	s.listener = l
	s.wg.Add(1)
	go s.periodicROAUpdater(ctx)
	s.stateMu.Unlock()

	s.logger.Infof("Daemon running with session id %d", s.getSession())

	// Listen for clients
	for {
		conn, err := l.Accept()
		if err != nil {
			if s.shuttingDown.Load() {
				return nil // graceful exit
			}
			s.logger.Errorf("accept error: %v", err)
			continue
		}

		s.wg.Add(1)
		go s.handleConnection(conn)
	}
}

// handleConnection handles a new client
func (s *Server) handleConnection(conn net.Conn) {
	defer s.wg.Done()
	defer conn.Close()

	if tcpConn, ok := conn.(*net.TCPConn); ok {
		_ = tcpConn.SetKeepAlive(true)
		_ = tcpConn.SetKeepAlivePeriod(30 * time.Second)
	}

	client := NewClient(conn, s.logger, s.cache)
	id := client.ID()
	s.clientsMu.Lock()
	s.clients[id] = client
	s.clientsMu.Unlock()

	s.logger.Infof("Client connected: %s", id)

	if err := client.Handle(); err != nil {
		s.logger.Warnf("Client %s error: %v", id, err)
	}

	s.clientsMu.Lock()
	delete(s.clients, id)
	s.clientsMu.Unlock()

	s.logger.Infof("Client disconnected: %s", id)
}

// Stop shuts down the server gracefully
func (s *Server) Stop(timeout time.Duration) error {
	s.stopOnce.Do(func() {
		s.shuttingDown.Store(true)

		s.stateMu.Lock()
		if s.cancelBackground != nil {
			s.cancelBackground()
		}

		s.logger.Info("Shutting down listener...")
		if s.listener != nil {
			_ = s.listener.Close()
		}
		ms := s.metricsSrv
		s.metricsSrv = nil
		s.stateMu.Unlock()

		if s.grpcServer != nil {
			s.logger.Info("Stopping gRPC server...")
			s.grpcServer.GracefulStop()
		}
		if ms != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = ms.shutdown(ctx)
			cancel()
		}

		// Close all client connections
		s.clientsMu.Lock()
		for _, client := range s.clients {
			client.Close()
		}
		s.clientsMu.Unlock()

		done := make(chan struct{})
		go func() {
			s.wg.Wait()
			close(done)
		}()

		select {
		case <-done:
			s.logger.Info("All connections closed cleanly")
		case <-time.After(timeout):
			s.logger.Warn("Shutdown timed out; some clients may still be active")
			s.stopErr = fmt.Errorf("timeout waiting for shutdown")
		}
	})

	return s.stopErr
}

// ListenAddr returns the actual address the server is listening on.
func (s *Server) ListenAddr() string {
	s.stateMu.Lock()
	defer s.stateMu.Unlock()
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return ""
}

// LoadROAs allows manual injection of ROAs into the cache.
// This is used for testing.
func (s *Server) LoadROAs(roas []ROA) {
	s.lock()
	s.cache.replaceRoas(filterExpired(roas, time.Now()))
	s.unlock()
}

// CacheSerial returns the current serial number of the cache.
func (s *Server) CacheSerial() uint32 {
	return s.getSerial()
}
