// Copyright © 2025 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

// Package hsm provides a client for Hardware State Manager integration
package hsm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// HSMComponent represents a component from HSM
type HSMComponent struct { //nolint:revive
	ID              string            `json:"ID"`
	Type            string            `json:"Type"`
	State           string            `json:"State"`
	Flag            string            `json:"Flag"`
	Enabled         bool              `json:"Enabled"`
	Role            string            `json:"Role"`
	SubRole         string            `json:"SubRole"`
	NID             int32             `json:"NID,omitempty"`
	NetType         string            `json:"NetType,omitempty"`
	Arch            string            `json:"Arch,omitempty"`
	Class           string            `json:"Class,omitempty"`
	ExtraProperties map[string]string `json:"ExtraProperties,omitempty"`
	LastUpdateTime  string            `json:"LastUpdateTime,omitempty"`
}

// HSMResponse represents the response from HSM components endpoint
type HSMResponse struct { //nolint:revive
	Components []HSMComponent `json:"Components"`
}

// HSMEthernetInterface represents network interface information from HSM
type HSMEthernetInterface struct { //nolint:revive
	MACAddress  string `json:"MACAddress"`
	IPAddress   string `json:"IPAddress,omitempty"`
	ComponentID string `json:"ComponentID"`
	Description string `json:"Description,omitempty"`
	Type        string `json:"Type,omitempty"`
	LastUpdate  string `json:"LastUpdate,omitempty"`
}

// HSMMembership represents group membership information from HSM
type HSMMembership struct {
	ID            string   `json:"id"`
	GroupLabels   []string `json:"groupLabels"`
	PartitionName string   `json:"partitionName"`
}

// HSMEthernetResponse represents the response from HSM ethernet interfaces endpoint
type HSMEthernetResponse struct { //nolint:revive
	EthernetInterfaces []HSMEthernetInterface `json:"EthernetInterfaces"`
}

// HSMConfig holds configuration for HSM client
type HSMConfig struct { //nolint:revive
	BaseURL                string                                `json:"baseURL"`
	Timeout                time.Duration                         `json:"timeout"`
	RetryAttempts          int                                   `json:"retryAttempts"`
	RetryDelay             time.Duration                         `json:"retryDelay"`
	CacheExpiry            time.Duration                         `json:"cacheExpiry"`
	AuthToken              string                                `json:"authToken,omitempty"`
	AuthTokenProvider      func(context.Context) (string, error) `json:"-"`
	AuthTokenStatsProvider func() map[string]interface{}         `json:"-"`
	ServiceTokenManager    *ServiceTokenManager                  `json:"-"`
	EnableCircuitBreaker   bool                                  `json:"enableCircuitBreaker"`
}

// DefaultHSMConfig returns a default HSM configuration
func DefaultHSMConfig() HSMConfig {
	return HSMConfig{
		Timeout:              30 * time.Second,
		RetryAttempts:        3,
		RetryDelay:           1 * time.Second,
		CacheExpiry:          5 * time.Minute,
		EnableCircuitBreaker: true,
	}
}

// HSMClient provides an interface to Hardware State Manager
type HSMClient struct { //nolint:revive
	config     HSMConfig
	httpClient *http.Client
	logger     *log.Logger
	cache      *HSMCache
}

// HSMCache provides caching for HSM responses to reduce load
type HSMCache struct { //nolint:revive
	components         map[string]*CacheEntry
	ethernetInterfaces map[string]*CacheEntry
	membership         map[string]*CacheEntry
	mu                 sync.RWMutex
	expiry             time.Duration
}

// CacheEntry represents a cached item with expiration
type CacheEntry struct {
	Data      interface{}
	ExpiresAt time.Time
}

// NewHSMCache creates a new HSM cache
func NewHSMCache(expiry time.Duration) *HSMCache {
	return &HSMCache{
		components:         make(map[string]*CacheEntry),
		ethernetInterfaces: make(map[string]*CacheEntry),
		membership:         make(map[string]*CacheEntry),
		expiry:             expiry,
	}
}

// GetComponent retrieves a component from cache if not expired
func (c *HSMCache) GetComponent(key string) (interface{}, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, exists := c.components[key]
	if !exists || time.Now().After(entry.ExpiresAt) {
		return nil, false
	}

	return entry.Data, true
}

// GetEthernet retrieves an ethernet interface from cache if not expired
func (c *HSMCache) GetEthernet(key string) (interface{}, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, exists := c.ethernetInterfaces[key]
	if !exists || time.Now().After(entry.ExpiresAt) {
		return nil, false
	}

	return entry.Data, true
}

func (c *HSMCache) GetMembership(key string) (interface{}, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, exists := c.membership[key]
	if !exists || time.Now().After(entry.ExpiresAt) {
		return nil, false
	}
	return entry.Data, true
}

// SetComponent stores a component in cache with expiration
func (c *HSMCache) SetComponent(key string, data interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.components[key] = &CacheEntry{
		Data:      data,
		ExpiresAt: time.Now().Add(c.expiry),
	}
}

// SetEthernet stores an ethernet interface in cache with expiration
func (c *HSMCache) SetEthernet(key string, data interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.ethernetInterfaces[key] = &CacheEntry{
		Data:      data,
		ExpiresAt: time.Now().Add(c.expiry),
	}
}

func (c *HSMCache) SetMembership(key string, data interface{}) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.membership[key] = &CacheEntry{
		Data:      data,
		ExpiresAt: time.Now().Add(c.expiry),
	}
}

func (c *HSMCache) replaceMemberships(memberships []HSMMembership) {
	c.mu.Lock()
	defer c.mu.Unlock()

	nextMemberships := make(map[string]*CacheEntry, len(memberships))
	expiresAt := time.Now().Add(c.expiry)
	for i := range memberships {
		membership := memberships[i]
		if strings.TrimSpace(membership.ID) == "" {
			continue
		}
		membershipCopy := membership
		nextMemberships[membershipCacheKey(membership.ID)] = &CacheEntry{
			Data:      &membershipCopy,
			ExpiresAt: expiresAt,
		}
	}
	c.membership = nextMemberships
}

func membershipCacheKey(componentID string) string {
	return fmt.Sprintf("membership_%s", componentID)
}

// NewHSMClient creates a new HSM client.
func NewHSMClient(config HSMConfig, logger *log.Logger) (*HSMClient, error) {
	if strings.TrimSpace(config.BaseURL) == "" {
		return nil, fmt.Errorf("hsm base URL is required")
	}

	if logger == nil {
		logger = log.New(log.Writer(), "hsm: ", log.LstdFlags)
	}

	httpClient := &http.Client{
		Timeout: config.Timeout,
		Transport: &http.Transport{
			MaxIdleConns:        10,
			MaxIdleConnsPerHost: 2,
			IdleConnTimeout:     30 * time.Second,
		},
	}

	cache := NewHSMCache(config.CacheExpiry)

	return &HSMClient{
		config:     config,
		httpClient: httpClient,
		logger:     logger,
		cache:      cache,
	}, nil
}

// GetComponents retrieves all components from HSM. It always reads HSM: the
// node sync calls it each interval, and a cached list would make the next
// sync reuse the previous one's answer.
func (c *HSMClient) GetComponents(ctx context.Context) ([]HSMComponent, error) {
	url := fmt.Sprintf("%s/hsm/v2/State/Components", c.config.BaseURL)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create HSM request: %w", err)
	}

	if err := c.addAuthHeader(ctx, req); err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to call HSM: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HSM returned status %d", resp.StatusCode)
	}

	var hsmResp HSMResponse
	if err := json.NewDecoder(resp.Body).Decode(&hsmResp); err != nil {
		return nil, fmt.Errorf("failed to decode HSM response: %w", err)
	}

	c.logger.Printf("Retrieved %d components from HSM", len(hsmResp.Components))
	return hsmResp.Components, nil
}

// GetComponent retrieves a specific component by ID from HSM
func (c *HSMClient) GetComponent(ctx context.Context, componentID string) (*HSMComponent, error) {
	// Check cache first
	cacheKey := fmt.Sprintf("component_%s", componentID)
	if data, found := c.cache.GetComponent(cacheKey); found {
		c.logger.Printf("HSM component cache hit for %s", componentID)
		return data.(*HSMComponent), nil
	}

	url := fmt.Sprintf("%s/hsm/v2/State/Components/%s", c.config.BaseURL, componentID)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create HSM request: %w", err)
	}

	if err := c.addAuthHeader(ctx, req); err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to call HSM: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck //nolint:errcheck

	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("component %s not found in HSM", componentID)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HSM returned status %d for component %s", resp.StatusCode, componentID)
	}

	var component HSMComponent
	if err := json.NewDecoder(resp.Body).Decode(&component); err != nil {
		return nil, fmt.Errorf("failed to decode HSM response: %w", err)
	}

	// Cache the result
	c.cache.SetComponent(cacheKey, &component)

	c.logger.Printf("Retrieved component %s from HSM", componentID)
	return &component, nil
}

// GetEthernetInterfaces retrieves all ethernet interfaces from HSM. It always
// reads HSM, as GetComponents does.
func (c *HSMClient) GetEthernetInterfaces(ctx context.Context) ([]HSMEthernetInterface, error) {
	url := fmt.Sprintf("%s/hsm/v2/Inventory/EthernetInterfaces", c.config.BaseURL)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create HSM request: %w", err)
	}

	if err := c.addAuthHeader(ctx, req); err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to call HSM: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HSM returned status %d", resp.StatusCode)
	}

	var interfaces []HSMEthernetInterface
	if err := json.NewDecoder(resp.Body).Decode(&interfaces); err != nil {
		return nil, fmt.Errorf("failed to decode HSM response: %w", err)
	}

	c.logger.Printf("Retrieved %d ethernet interfaces from HSM", len(interfaces))
	return interfaces, nil
}

// GetMemberships retrieves all node memberships from HSM and replaces the membership cache.
func (c *HSMClient) GetMemberships(ctx context.Context) ([]HSMMembership, error) {
	url := fmt.Sprintf("%s/hsm/v2/memberships?type=node", c.config.BaseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create HSM memberships request: %w", err)
	}

	if err := c.addAuthHeader(ctx, req); err != nil {
		return nil, err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to call HSM memberships endpoint: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HSM returned status %d", resp.StatusCode)
	}

	var memberships []HSMMembership
	if err := json.NewDecoder(resp.Body).Decode(&memberships); err != nil {
		return nil, fmt.Errorf("failed to decode HSM memberships response: %w", err)
	}

	c.cache.replaceMemberships(memberships)
	c.logger.Printf("Retrieved %d memberships from HSM", len(memberships))
	return memberships, nil
}

// CachedMembership retrieves a component membership from cache without live HSM fallback.
func (c *HSMClient) CachedMembership(componentID string) (*HSMMembership, bool) {
	data, found := c.cache.GetMembership(membershipCacheKey(componentID))
	if !found {
		return nil, false
	}
	membership, ok := data.(*HSMMembership)
	if !ok {
		return nil, false
	}
	return membership, true
}

func (c *HSMClient) GetMembership(ctx context.Context, componentID string) (*HSMMembership, error) {
	//check cache
	cacheKey := membershipCacheKey(componentID)
	if data, found := c.cache.GetMembership(cacheKey); found {
		c.logger.Printf("HSM membership cache hit for %s", componentID)
		return data.(*HSMMembership), nil
	}

	url := fmt.Sprintf("%s/hsm/v2/memberships/%s", c.config.BaseURL, componentID)
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create HSM membership request: %w", err)
	}

	if err := c.addAuthHeader(ctx, req); err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to call HSM membership endpoint: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HSM returned status %d", resp.StatusCode)
	}
	var membership HSMMembership
	if err := json.NewDecoder(resp.Body).Decode(&membership); err != nil {
		return nil, fmt.Errorf("failed to decode HSM response: %w", err)
	}

	c.cache.SetMembership(cacheKey, &membership)

	c.logger.Printf("Retrieved %d group memberships from HSM for component %s", len(membership.GroupLabels), componentID)

	return &membership, nil
}

// ErrNotFound reports that HSM has no record for a lookup.
var ErrNotFound = errors.New("not found in HSM")

// FindEthernetInterfaces returns the ethernet interfaces HSM lists for one
// query filter, such as MACAddress or ComponentID, read uncached. HSM ignores
// a filter key it does not know, so a caller checks each interface it gets.
func (c *HSMClient) FindEthernetInterfaces(ctx context.Context, key, value string) ([]HSMEthernetInterface, error) {
	var interfaces []HSMEthernetInterface
	path := "/hsm/v2/Inventory/EthernetInterfaces?" + url.Values{key: {value}}.Encode()
	if err := c.getUncached(ctx, path, &interfaces); err != nil {
		return nil, err
	}
	return interfaces, nil
}

// FetchComponentByNID returns the node with a NID, read from HSM uncached.
func (c *HSMClient) FetchComponentByNID(ctx context.Context, nid string) (*HSMComponent, error) {
	var component HSMComponent
	if err := c.getUncached(ctx, "/hsm/v2/State/Components/ByNID/"+url.PathEscape(nid), &component); err != nil {
		return nil, err
	}
	return &component, nil
}

// FetchComponent returns the component with an xname, read from HSM uncached.
func (c *HSMClient) FetchComponent(ctx context.Context, xname string) (*HSMComponent, error) {
	var component HSMComponent
	if err := c.getUncached(ctx, "/hsm/v2/State/Components/"+url.PathEscape(xname), &component); err != nil {
		return nil, err
	}
	return &component, nil
}

// FetchMembership returns a component's group membership, read from HSM
// uncached.
func (c *HSMClient) FetchMembership(ctx context.Context, xname string) (*HSMMembership, error) {
	var membership HSMMembership
	if err := c.getUncached(ctx, "/hsm/v2/memberships/"+url.PathEscape(xname), &membership); err != nil {
		return nil, err
	}
	return &membership, nil
}

// getUncached sends one GET to HSM, bypassing the client cache, and decodes the
// JSON answer into dest. HSM's 404 becomes an error wrapping ErrNotFound.
func (c *HSMClient) getUncached(ctx context.Context, path string, dest interface{}) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.config.BaseURL+path, nil)
	if err != nil {
		return fmt.Errorf("failed to create HSM request: %w", err)
	}
	if err := c.addAuthHeader(ctx, req); err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("failed to call HSM: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%s %w", path, ErrNotFound)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HSM returned status %d for %s", resp.StatusCode, path)
	}
	if err := json.NewDecoder(resp.Body).Decode(dest); err != nil {
		return fmt.Errorf("failed to decode HSM response for %s: %w", path, err)
	}
	return nil
}

// Health checks if HSM is reachable and responding
func (c *HSMClient) Health(ctx context.Context) error {
	url := fmt.Sprintf("%s/hsm/v2/service/ready", c.config.BaseURL)

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return fmt.Errorf("failed to create HSM health request: %w", err)
	}

	if err := c.addAuthHeader(ctx, req); err != nil {
		return err
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("HSM health check failed: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck //nolint:errcheck

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HSM health check returned status %d", resp.StatusCode)
	}

	return nil
}

// ClearCache clears all cached HSM data
func (c *HSMClient) ClearCache() {
	c.cache.mu.Lock()
	defer c.cache.mu.Unlock()

	c.cache.components = make(map[string]*CacheEntry)
	c.cache.ethernetInterfaces = make(map[string]*CacheEntry)
	c.cache.membership = make(map[string]*CacheEntry)

	c.logger.Printf("HSM cache cleared")
}

// GetStats returns client statistics
func (c *HSMClient) GetStats(ctx context.Context) map[string]interface{} { //nolint:revive
	stats := map[string]interface{}{
		"hsm_base_url":    c.config.BaseURL,
		"cache_enabled":   c.cache != nil,
		"authenticated":   c.config.AuthToken != "" || c.config.AuthTokenProvider != nil || c.config.ServiceTokenManager != nil,
		"cache_expiry":    c.cache.expiry.String(),
		"request_timeout": c.config.Timeout.String(),
	}

	// Add cache stats if available
	if c.cache != nil {
		c.cache.mu.RLock()
		componentCount := len(c.cache.components)
		interfaceCount := len(c.cache.ethernetInterfaces)
		c.cache.mu.RUnlock()

		stats["cached_components"] = componentCount
		stats["cached_interfaces"] = interfaceCount
	}

	if c.config.AuthTokenStatsProvider != nil {
		stats["auth_token_stats"] = c.config.AuthTokenStatsProvider()
	} else if c.config.ServiceTokenManager != nil {
		stats["auth_token_stats"] = c.config.ServiceTokenManager.Stats()
	}

	return stats
}

func (c *HSMClient) addAuthHeader(ctx context.Context, req *http.Request) error {
	token := strings.TrimSpace(c.config.AuthToken)

	if c.config.AuthTokenProvider != nil {
		providerToken, err := c.config.AuthTokenProvider(ctx)
		if err != nil {
			return fmt.Errorf("failed to resolve HSM auth token: %w", err)
		}
		token = strings.TrimSpace(providerToken)
	} else if c.config.ServiceTokenManager != nil {
		if err := c.config.ServiceTokenManager.RefreshTokenIfNeeded(ctx); err != nil {
			return fmt.Errorf("failed to resolve HSM auth token: %w", err)
		}
		serviceToken := c.config.ServiceTokenManager.GetServiceToken()
		if serviceToken != nil {
			token = strings.TrimSpace(serviceToken.Token)
		}
	}

	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	return nil
}
