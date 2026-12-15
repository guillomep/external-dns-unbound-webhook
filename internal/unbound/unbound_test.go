package unbound

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/codingconcepts/env"
	unboundlib "github.com/guillomep/go-unbound"
	log "github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"
)

// Compile time check for interface conformance
var _ contextClient = &mockClient{}

type mockClient struct {
	records  []unboundlib.RR
	readErr  error
	writeErr error
	failOn   string
	block    bool
	started  chan struct{}
	calls    []string
	contexts []context.Context
}

func (m *mockClient) LocalData() []unboundlib.RR { return m.records }
func (m *mockClient) LocalDataContext(ctx context.Context) ([]unboundlib.RR, error) {
	m.contexts = append(m.contexts, ctx)
	if m.block {
		close(m.started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return m.records, m.readErr
}
func (m *mockClient) AddLocalData(rr unboundlib.RR) error {
	return m.AddLocalDataContext(context.Background(), rr)
}
func (m *mockClient) AddLocalDataContext(ctx context.Context, rr unboundlib.RR) error {
	m.calls = append(m.calls, "add:"+rr.Name)
	m.contexts = append(m.contexts, ctx)
	if m.failOn == rr.Name {
		return errors.New("write failed")
	}
	if m.block {
		close(m.started)
		<-ctx.Done()
		return ctx.Err()
	}
	if m.writeErr != nil {
		return m.writeErr
	}
	m.records = append(m.records, rr)
	return nil
}
func (m *mockClient) RemoveLocalData(rr unboundlib.RR) error {
	return m.RemoveLocalDataContext(context.Background(), rr)
}
func (m *mockClient) RemoveLocalDataContext(ctx context.Context, rr unboundlib.RR) error {
	m.calls = append(m.calls, "remove:"+rr.Name)
	m.contexts = append(m.contexts, ctx)
	if m.writeErr != nil {
		return m.writeErr
	}
	for i, r := range m.records {
		if r == rr {
			m.records = append(m.records[:i], m.records[i+1:]...)
		}
	}
	return nil
}

func TestConfigurationDefault(t *testing.T) {
	config := Configuration{}
	t.Setenv("UNBOUND_HOST", "testhost")
	if err := env.Set(&config); err != nil {
		t.Fatal(err)
	}

	assert.Equal(t, config.Host, "testhost")
	assert.Empty(t, config.CaPemPath)
	assert.Empty(t, config.KeyPemPath)
	assert.Empty(t, config.CertPemPath)
	assert.False(t, config.DryRun)
	assert.Equal(t, 300, config.DefaultTTL)
	assert.Empty(t, config.DomainFilter)
	assert.Empty(t, config.ExcludeDomains)
	assert.Empty(t, config.RegexDomainFilter)
	assert.Empty(t, config.RegexDomainExclusion)
}

func TestConfigurationHostRequired(t *testing.T) {
	config := Configuration{}
	if err := env.Set(&config); err == nil {
		t.Fatal("Should failed because host is required")
	}
}

func TestNewProviderRejectsKeyWithoutCertificate(t *testing.T) {
	for _, caPath := range []string{"", "./notexist"} {
		t.Run("ca="+caPath, func(t *testing.T) {
			p, err := NewProvider(&Configuration{
				Host:       "testing",
				CaPemPath:  caPath,
				KeyPemPath: "./notexist",
			})
			assert.Nil(t, p)
			assert.EqualError(t, err, "UNBOUND_KEY_PEM_PATH requires UNBOUND_CERT_PEM_PATH to be set")
		})
	}
}

func TestNewProvider(t *testing.T) {
	p, err := NewProvider(&Configuration{CaPemPath: "./notexist", KeyPemPath: "./notexist", CertPemPath: "./notexist"})
	assert.Nil(t, p)
	assert.NotNil(t, err)

	p, err = NewProvider(&Configuration{Host: "testing", DryRun: true})
	assert.NotNil(t, p)
	assert.Nil(t, err)
	assert.NotNil(t, p.client)
	assert.True(t, p.dryRun)
	assert.NotNil(t, p.domainFilter)
}

func TestRecordsLogging(t *testing.T) {
	tests := []struct {
		name       string
		level      log.Level
		wantCount  bool
		wantRecord bool
	}{
		{name: "info", level: log.InfoLevel, wantCount: true},
		{name: "debug", level: log.DebugLevel, wantCount: true, wantRecord: true},
		{name: "warn", level: log.WarnLevel},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			logger := log.StandardLogger()
			originalOutput, originalLevel := logger.Out, logger.Level
			logger.SetOutput(&output)
			logger.SetLevel(tt.level)
			t.Cleanup(func() {
				logger.SetOutput(originalOutput)
				logger.SetLevel(originalLevel)
			})

			p := &UnboundProvider{
				client:       &mockClient{records: []unboundlib.RR{{Name: "logging.test", TTL: 300, Type: "A", Value: "192.0.2.1"}}},
				domainFilter: endpoint.NewDomainFilter(nil),
			}
			_, err := p.Records(context.Background())
			assert.NoError(t, err)
			if tt.wantCount {
				assert.Contains(t, output.String(), "Read 1 records from Unbound")
			} else {
				assert.NotContains(t, output.String(), "Read 1 records from Unbound")
			}
			if tt.wantRecord {
				assert.Contains(t, output.String(), "192.0.2.1")
			} else {
				assert.NotContains(t, output.String(), "192.0.2.1")
			}
		})
	}
}

func TestRecords(t *testing.T) {
	tests := []struct {
		name     string
		records  []unboundlib.RR
		expected []*endpoint.Endpoint
		config   Configuration
	}{
		{
			name:     "no record",
			records:  []unboundlib.RR{},
			expected: []*endpoint.Endpoint{},
			config:   Configuration{},
		},
		{
			name: "with records",
			records: []unboundlib.RR{
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
			},
			expected: []*endpoint.Endpoint{
				endpoint.NewEndpointWithTTL("test.lan", "A", endpoint.TTL(300), "192.168.1.1"),
				endpoint.NewEndpointWithTTL("a.example.com", "CNAME", endpoint.TTL(3600), "abc.def"),
			},
			config: Configuration{},
		},
		{
			name: "with records with domain filter",
			records: []unboundlib.RR{
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
			},
			expected: []*endpoint.Endpoint{
				endpoint.NewEndpointWithTTL("a.example.com", "CNAME", endpoint.TTL(3600), "abc.def"),
			},
			config: Configuration{
				DomainFilter: []string{"example.com"},
			},
		},
		{
			name: "with records with domain exclude",
			records: []unboundlib.RR{
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
			},
			expected: []*endpoint.Endpoint{
				endpoint.NewEndpointWithTTL("test.lan", "A", endpoint.TTL(300), "192.168.1.1"),
			},
			config: Configuration{
				ExcludeDomains: []string{"example.com"},
			},
		},
		{
			name: "with records with regex filter",
			records: []unboundlib.RR{
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
			},
			expected: []*endpoint.Endpoint{
				endpoint.NewEndpointWithTTL("a.example.com", "CNAME", endpoint.TTL(3600), "abc.def"),
			},
			config: Configuration{
				RegexDomainFilter: ".*.com",
			},
		},
		{
			name: "with records with regex exclude",
			records: []unboundlib.RR{
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
				{Name: "a.test.lan", TTL: 3600, Type: "CNAME", Value: "abc.def"},
			},
			expected: []*endpoint.Endpoint{
				endpoint.NewEndpointWithTTL("test.lan", "A", endpoint.TTL(300), "192.168.1.1"),
			},
			config: Configuration{
				RegexDomainFilter:    ".*.lan",
				RegexDomainExclusion: "^a.*",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &UnboundProvider{
				client:       &mockClient{records: tt.records},
				domainFilter: GetDomainFilter(tt.config),
			}

			result, err := p.Records(context.TODO())
			assert.Nil(t, err)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestRecordsBackendError(t *testing.T) {
	backendErr := errors.New("TLS failure")
	p := &UnboundProvider{client: &mockClient{records: []unboundlib.RR{{Name: "partial"}}, readErr: backendErr}, domainFilter: endpoint.NewDomainFilter(nil), timeout: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := p.Records(ctx)
	assert.ErrorIs(t, err, backendErr)
	assert.ErrorIs(t, err, context.Canceled)
	assert.Nil(t, got)
}

func TestRecordsCancellation(t *testing.T) {
	m := &mockClient{block: true, started: make(chan struct{})}
	p := &UnboundProvider{client: m, timeout: time.Second, domainFilter: endpoint.NewDomainFilter(nil)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := p.Records(ctx); done <- err }()
	<-m.started
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
}

func TestRecordsTimeout(t *testing.T) {
	m := &mockClient{block: true, started: make(chan struct{})}
	p := &UnboundProvider{client: m, timeout: 10 * time.Millisecond, domainFilter: endpoint.NewDomainFilter(nil)}
	_, err := p.Records(context.Background())
	assert.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestApplyChangesCancellationStopsLaterWrites(t *testing.T) {
	m := &mockClient{block: true, started: make(chan struct{})}
	p := &UnboundProvider{client: m, timeout: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	changes := &plan.Changes{Create: []*endpoint.Endpoint{
		endpoint.NewEndpoint("first.test", "A", "192.0.2.1"),
		endpoint.NewEndpoint("second.test", "A", "192.0.2.2"),
	}}
	done := make(chan error, 1)
	go func() { done <- p.ApplyChanges(ctx, changes) }()
	<-m.started
	cancel()
	assert.ErrorIs(t, <-done, context.Canceled)
	assert.Equal(t, []string{"add:first.test"}, m.calls)
}

func TestApplyChangesStopsAndPropagatesContext(t *testing.T) {
	backendErr := errors.New("backend failure")
	m := &mockClient{writeErr: backendErr}
	p := &UnboundProvider{client: m, timeout: time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	changes := &plan.Changes{Create: []*endpoint.Endpoint{
		endpoint.NewEndpoint("first.test", "A", "192.0.2.1"),
		endpoint.NewEndpoint("second.test", "A", "192.0.2.2"),
	}}
	err := p.ApplyChanges(ctx, changes)
	assert.ErrorIs(t, err, backendErr)
	assert.Equal(t, []string{"add:first.test"}, m.calls)
	assert.NotSame(t, ctx, m.contexts[0])
	assert.ErrorIs(t, m.contexts[0].Err(), context.Canceled)
	gotDeadline, gotOK := m.contexts[0].Deadline()
	wantDeadline, wantOK := ctx.Deadline()
	assert.True(t, gotOK && wantOK)
	assert.True(t, gotDeadline.Before(wantDeadline))
}

func TestOperationContextBoundedAndCallerDeadline(t *testing.T) {
	p := &UnboundProvider{timeout: 30 * time.Millisecond}
	parent, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	ctx, done := p.operationContext(parent)
	defer done()
	deadline, ok := ctx.Deadline()
	parentDeadline, _ := parent.Deadline()
	assert.True(t, ok)
	assert.True(t, deadline.Before(parentDeadline))

	short, stop := context.WithTimeout(context.Background(), time.Millisecond)
	defer stop()
	ctx, done = p.operationContext(short)
	defer done()
	got, _ := ctx.Deadline()
	want, _ := short.Deadline()
	assert.Equal(t, want, got)
}

func TestTimeoutConfiguration(t *testing.T) {
	t.Setenv("UNBOUND_HOST", "testhost")
	config := Configuration{}
	assert.NoError(t, env.Set(&config))
	assert.Equal(t, "30s", config.Timeout)

	t.Setenv("UNBOUND_TIMEOUT", "250ms")
	assert.NoError(t, env.Set(&config))
	assert.Equal(t, "250ms", config.Timeout)
	p, err := NewProvider(&config)
	assert.NoError(t, err)
	assert.Equal(t, 250*time.Millisecond, p.timeout)

	config.Timeout = "not-a-duration"
	_, err = NewProvider(&config)
	assert.Error(t, err)
	config.Timeout = "-1s"
	_, err = NewProvider(&config)
	assert.Error(t, err)
	config.Timeout = "0"
	_, err = NewProvider(&config)
	assert.Error(t, err)
}

func TestApplyChange(t *testing.T) {
	tests := []struct {
		name     string
		records  []unboundlib.RR
		expected []unboundlib.RR
		changes  plan.Changes
	}{
		{
			name: "no changes",
			records: []unboundlib.RR{
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
			},
			expected: []unboundlib.RR{
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
			},
			changes: plan.Changes{},
		},
		{
			name:    "no record before",
			records: []unboundlib.RR{},
			expected: []unboundlib.RR{
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
			},
			changes: plan.Changes{
				Create: []*endpoint.Endpoint{
					endpoint.NewEndpointWithTTL("test.lan", "A", endpoint.TTL(300), "192.168.1.1"),
				},
			},
		},
		{
			name: "record before",
			records: []unboundlib.RR{
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
			},
			expected: []unboundlib.RR{
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
			},
			changes: plan.Changes{
				Create: []*endpoint.Endpoint{
					endpoint.NewEndpointWithTTL("test.lan", "A", endpoint.TTL(300), "192.168.1.1"),
				},
			},
		},
		{
			name: "record no ttl",
			records: []unboundlib.RR{
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
			},
			expected: []unboundlib.RR{
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
				{Name: "test.lan", TTL: 7200, Type: "A", Value: "192.168.1.1"},
			},
			changes: plan.Changes{
				Create: []*endpoint.Endpoint{
					endpoint.NewEndpoint("test.lan", "A", "192.168.1.1"),
				},
			},
		},
		{
			name: "record delete existing",
			records: []unboundlib.RR{
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
			},
			expected: []unboundlib.RR{
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
			},
			changes: plan.Changes{
				Delete: []*endpoint.Endpoint{
					endpoint.NewEndpointWithTTL("test.lan", "A", endpoint.TTL(300), "192.168.1.1"),
				},
			},
		},
		{
			name: "record delete not exist",
			records: []unboundlib.RR{
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
			},
			expected: []unboundlib.RR{
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
			},
			changes: plan.Changes{
				Delete: []*endpoint.Endpoint{
					endpoint.NewEndpointWithTTL("test.lan", "A", endpoint.TTL(300), "192.168.1.1"),
				},
			},
		},
		{
			name: "record update existing",
			records: []unboundlib.RR{
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
			},
			expected: []unboundlib.RR{
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.2"},
			},
			changes: plan.Changes{
				UpdateOld: []*endpoint.Endpoint{
					endpoint.NewEndpointWithTTL("test.lan", "A", endpoint.TTL(300), "192.168.1.1"),
				},
				UpdateNew: []*endpoint.Endpoint{
					endpoint.NewEndpointWithTTL("test.lan", "A", endpoint.TTL(300), "192.168.1.2"),
				},
			},
		},
		{
			name: "record update not exist",
			records: []unboundlib.RR{
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
			},
			expected: []unboundlib.RR{
				{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
				{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
				{Name: "a.test.lan", TTL: 300, Type: "A", Value: "192.168.1.2"},
			},
			changes: plan.Changes{
				UpdateOld: []*endpoint.Endpoint{
					endpoint.NewEndpointWithTTL("a.test.lan", "A", endpoint.TTL(300), "192.168.1.1"),
				},
				UpdateNew: []*endpoint.Endpoint{
					endpoint.NewEndpointWithTTL("a.test.lan", "A", endpoint.TTL(300), "192.168.1.2"),
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := mockClient{records: tt.records}
			p := &UnboundProvider{
				client:     &m,
				defaultTTL: 7200,
			}

			err := p.ApplyChanges(context.TODO(), &tt.changes)
			assert.Nil(t, err)
			assert.Equal(t, tt.expected, m.records)
		})
	}
}

func TestApplyChangesPartialWriteFailure(t *testing.T) {
	var output bytes.Buffer
	originalOutput := log.StandardLogger().Out
	originalLevel := log.GetLevel()
	log.SetOutput(&output)
	log.SetLevel(log.InfoLevel)
	t.Cleanup(func() {
		log.SetOutput(originalOutput)
		log.SetLevel(originalLevel)
	})

	m := mockClient{failOn: "b.test.lan"}
	p := &UnboundProvider{client: &m}
	changes := plan.Changes{Create: []*endpoint.Endpoint{
		endpoint.NewEndpointWithTTL("a.test.lan", "A", endpoint.TTL(300), "192.0.2.1"),
		endpoint.NewEndpointWithTTL("b.test.lan", "A", endpoint.TTL(300), "192.0.2.2"),
	}}
	assert.Error(t, p.ApplyChanges(context.Background(), &changes))
	assert.Contains(t, output.String(), "Wrote 1 records to Unbound")
	assert.NotContains(t, output.String(), "Wrote 2 records to Unbound")
	assert.Equal(t, []string{"add:a.test.lan", "add:b.test.lan"}, m.calls)
}

func TestApplyChangesSuccessfulWriteCount(t *testing.T) {
	var output bytes.Buffer
	logger := log.StandardLogger()
	originalOutput, originalLevel := logger.Out, logger.Level
	logger.SetOutput(&output)
	logger.SetLevel(log.InfoLevel)
	t.Cleanup(func() {
		logger.SetOutput(originalOutput)
		logger.SetLevel(originalLevel)
	})

	p := &UnboundProvider{client: &mockClient{}}
	changes := &plan.Changes{Create: []*endpoint.Endpoint{
		endpoint.NewEndpoint("first.test", "A", "192.0.2.1"),
		endpoint.NewEndpoint("second.test", "A", "192.0.2.2"),
	}}
	assert.NoError(t, p.ApplyChanges(context.Background(), changes))
	assert.Contains(t, output.String(), "Wrote 2 records to Unbound")
}

func TestApplyChangesDryRun(t *testing.T) {
	expected := []unboundlib.RR{
		{Name: "test.lan", TTL: 300, Type: "A", Value: "192.168.1.1"},
		{Name: "a.example.com", TTL: 3600, Type: "CNAME", Value: "abc.def"},
	}

	m := mockClient{records: expected}
	p := &UnboundProvider{
		client: &m,
		dryRun: true,
	}

	changes := plan.Changes{
		Create: []*endpoint.Endpoint{
			endpoint.NewEndpointWithTTL("a.test.lan", "A", endpoint.TTL(300), "192.168.1.2"),
		},
		Delete: []*endpoint.Endpoint{
			endpoint.NewEndpointWithTTL("a.example.com", "CNAME", endpoint.TTL(3600), "abc.def"),
		},
		UpdateOld: []*endpoint.Endpoint{
			endpoint.NewEndpointWithTTL("test.lan", "A", endpoint.TTL(300), "192.168.1.1"),
		},
		UpdateNew: []*endpoint.Endpoint{
			endpoint.NewEndpointWithTTL("test.lan", "A", endpoint.TTL(300), "192.168.1.2"),
		},
	}

	var output bytes.Buffer
	logger := log.StandardLogger()
	originalOutput, originalLevel := logger.Out, logger.Level
	logger.SetOutput(&output)
	logger.SetLevel(log.InfoLevel)
	t.Cleanup(func() {
		logger.SetOutput(originalOutput)
		logger.SetLevel(originalLevel)
	})

	err := p.ApplyChanges(context.TODO(), &changes)
	assert.Nil(t, err)
	assert.Equal(t, expected, m.records)
	assert.NotContains(t, output.String(), "Wrote ")
}

func TestAdjustEndpoints(t *testing.T) {
	input := []*endpoint.Endpoint{
		endpoint.NewEndpointWithTTL("a.test.lan", "A", endpoint.TTL(300), "192.168.1.1"),
		endpoint.NewEndpointWithTTL("b.test.lan.", "A", endpoint.TTL(300), "192.168.1.2"),
	}
	expected := []*endpoint.Endpoint{
		{DNSName: "a.test.lan.", RecordType: "A", RecordTTL: endpoint.TTL(300), Targets: []string{"192.168.1.1"}, Labels: endpoint.Labels{}},
		{DNSName: "b.test.lan.", RecordType: "A", RecordTTL: endpoint.TTL(300), Targets: []string{"192.168.1.2"}, Labels: endpoint.Labels{}},
	}
	p := &UnboundProvider{}

	result, err := p.AdjustEndpoints(input)
	assert.Nil(t, err)
	assert.Equal(t, expected, result)
}
