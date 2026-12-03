// Copyright © 2025 OpenCHAMI a Series of LF Projects, LLC
//
// SPDX-License-Identifier: MIT

// Package hsm handles the HSM integration service for boot script service
package hsm

import (
	"context"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	v1 "github.com/openchami/boot-service/apis/boot.openchami.io/v1"
	"github.com/openchami/boot-service/pkg/client"
	"github.com/openchami/boot-service/pkg/validation"
)

// IntegrationService provides HSM integration for the boot service
type IntegrationService struct {
	hsmClient    *HSMClient
	bootClient   client.Client
	logger       *log.Logger
	syncEnabled  bool
	syncInterval time.Duration
}

// IntegrationConfig holds configuration for HSM integration
type IntegrationConfig struct {
	HSMConfig    HSMConfig     `json:"hsm"`
	SyncEnabled  bool          `json:"syncEnabled"`
	SyncInterval time.Duration `json:"syncInterval"`
}

// DefaultIntegrationConfig returns default integration configuration
func DefaultIntegrationConfig() IntegrationConfig {
	return IntegrationConfig{
		HSMConfig:    DefaultHSMConfig(),
		SyncEnabled:  true,
		SyncInterval: 5 * time.Minute,
	}
}

// NewIntegrationService creates a new HSM integration service
func NewIntegrationService(config IntegrationConfig, bootClient client.Client, logger *log.Logger) (*IntegrationService, error) {
	if logger == nil {
		logger = log.New(log.Writer(), "hsm-integration: ", log.LstdFlags)
	}

	hsmClient, err := NewHSMClient(config.HSMConfig, logger)
	if err != nil {
		return nil, err
	}

	return &IntegrationService{
		hsmClient:    hsmClient,
		bootClient:   bootClient,
		logger:       logger,
		syncEnabled:  config.SyncEnabled,
		syncInterval: config.SyncInterval,
	}, nil
}

func NewIntegrationServiceWithClient(hsmClient *HSMClient, config IntegrationConfig, bootClient client.Client, logger *log.Logger) (*IntegrationService, error) {
	if logger == nil {
		logger = log.New(log.Writer(), "hsm-integration: ", log.LstdFlags)
	}

	if hsmClient == nil {
		return nil, fmt.Errorf("hsm client is required")
	}

	return &IntegrationService{
		hsmClient:    hsmClient,
		bootClient:   bootClient,
		logger:       logger,
		syncEnabled:  config.SyncEnabled,
		syncInterval: config.SyncInterval,
	}, nil
}

// SyncNodesFromHSM synchronizes node data from HSM to the boot service
//
// Each sync reads HSM afresh. A failed read returns before the node store is
// touched, so the boot service keeps serving the nodes it stored last.
func (s *IntegrationService) SyncNodesFromHSM(ctx context.Context) error {
	s.logger.Printf("Starting HSM node synchronization")

	// Get components from HSM
	components, err := s.hsmClient.GetComponents(ctx)
	if err != nil {
		return fmt.Errorf("failed to get components from HSM: %w", err)
	}

	// Filter for compute nodes
	var computeNodes []HSMComponent
	for _, comp := range components {
		if isSyncedNode(comp) {
			computeNodes = append(computeNodes, comp)
		}
	}

	s.logger.Printf("Found %d compute nodes in HSM", len(computeNodes))

	// Get ethernet interfaces for MAC address mapping
	interfaces, err := s.hsmClient.GetEthernetInterfaces(ctx)
	if err != nil {
		return fmt.Errorf("failed to get ethernet interfaces from HSM: %w", err)
	}

	// Create MAC address lookup map
	macMap := bootMACs(interfaces) // componentID -> MAC

	memberships, err := s.hsmClient.GetMemberships(ctx)
	if err != nil {
		return fmt.Errorf("failed to refresh HSM memberships cache: %w", err)
	}
	membershipMap := make(map[string]HSMMembership, len(memberships))
	for _, membership := range memberships {
		if membership.ID == "" {
			continue
		}
		membershipMap[membership.ID] = membership
	}
	for _, comp := range computeNodes {
		if _, found := membershipMap[comp.ID]; !found {
			return fmt.Errorf("missing HSM membership data for compute node %s", comp.ID)
		}
	}

	// Get existing nodes from boot service
	existingNodes, err := s.bootClient.GetNodes(ctx)
	if err != nil {
		return fmt.Errorf("failed to get existing nodes: %w", err)
	}

	// Create lookup map for existing nodes
	existingMap := make(map[string]*v1.Node)
	for i := range existingNodes {
		existingMap[existingNodes[i].Spec.XName] = &existingNodes[i]
	}

	// Sync each compute node
	var created, updated, skipped int
	for _, comp := range computeNodes {
		groups := append([]string(nil), membershipMap[comp.ID].GroupLabels...)
		err := s.syncNode(ctx, comp, macMap, groups, existingMap)
		if err != nil {
			s.logger.Printf("Warning: Failed to sync node %s: %v", comp.ID, err)
			continue
		}

		// Track what we did
		if existing, exists := existingMap[comp.ID]; exists {
			if s.needsUpdate(comp, macMap, groups, existing) {
				updated++
			} else {
				skipped++
			}
		} else {
			created++
		}
	}

	s.logger.Printf("HSM sync complete: %d created, %d updated, %d skipped", created, updated, skipped)
	return nil
}

// syncNode synchronizes a single node from HSM
func (s *IntegrationService) syncNode(ctx context.Context, comp HSMComponent, macMap map[string]string, groups []string, existingMap map[string]*v1.Node) error {
	// Check if node already exists
	existing, exists := existingMap[comp.ID]

	// Create node spec from HSM data
	nodeSpec := nodeSpecFromHSM(comp, macMap[comp.ID], groups)

	if exists {
		// Update existing node if needed
		if s.needsUpdate(comp, macMap, groups, existing) {
			updateReq := client.UpdateNodeRequest{
				Spec: nodeSpec,
			}

			_, err := s.bootClient.UpdateNode(ctx, existing.Metadata.UID, updateReq)
			if err != nil {
				return fmt.Errorf("failed to update node %s: %w", comp.ID, err)
			}

			s.logger.Printf("Updated node %s from HSM", comp.ID)
		}
	} else {
		// Create new node
		createReq := client.CreateNodeRequest{
			Spec: nodeSpec,
		}
		createReq.Metadata.Name = comp.ID

		_, err := s.bootClient.CreateNode(ctx, createReq)
		if err != nil {
			return fmt.Errorf("failed to create node %s: %w", comp.ID, err)
		}

		s.logger.Printf("Created node %s from HSM", comp.ID)
	}

	return nil
}

// isSyncedNode reports whether the sync keeps a node for an HSM component.
func isSyncedNode(comp HSMComponent) bool {
	return comp.Type == "Node" && (comp.Role == "Compute" || comp.Role == "Application")
}

// bootMACs maps each component to the boot MAC the sync stores for it.
func bootMACs(interfaces []HSMEthernetInterface) map[string]string {
	macs := make(map[string]string)
	for _, iface := range interfaces {
		if iface.Type == "Node" {
			macs[iface.ComponentID] = iface.MACAddress
		}
	}
	return macs
}

// nodeSpecFromHSM is the node the sync stores for an HSM component.
func nodeSpecFromHSM(comp HSMComponent, bootMAC string, groups []string) v1.NodeSpec {
	return v1.NodeSpec{
		XName:   comp.ID,
		NID:     comp.NID,
		BootMAC: bootMAC,
		Role:    comp.Role,
		SubRole: comp.SubRole,
		Groups:  groups,
	}
}

// needsUpdate checks if a node needs to be updated based on HSM data
func (s *IntegrationService) needsUpdate(comp HSMComponent, macMap map[string]string, groups []string, existing *v1.Node) bool {
	// Check if NID changed
	if comp.NID != existing.Spec.NID {
		return true
	}

	// Check if Role changed
	if comp.Role != existing.Spec.Role {
		return true
	}

	// Check if SubRole changed
	if comp.SubRole != existing.Spec.SubRole {
		return true
	}

	// Check if membership has changed
	if !stringSlicesEqual(groups, existing.Spec.Groups) {
		return true
	}

	// Check if MAC address changed
	bootMAC := macMap[comp.ID]
	return bootMAC != existing.Spec.BootMAC
}

// ResolveNodeByIdentifier looks one node up in HSM and returns the node the
// next sync would store for it, or an error wrapping ErrNotFound if that sync
// would store none. The bootscript controller asks it after a node store miss,
// so a node added to HSM since the last sync resolves on its first request.
// The node is not stored; the sync still does that.
//
// The identifier is parsed as the controller parses it: an xname, a NID, or a
// MAC address, in that order. Every read goes to HSM uncached, so the node is
// built from one view of HSM, as a sync builds it.
func (s *IntegrationService) ResolveNodeByIdentifier(ctx context.Context, identifier string) (*v1.Node, error) {
	var comp *HSMComponent
	var requestMAC string
	var err error
	nid, nidErr := strconv.Atoi(identifier)
	switch {
	case validation.ValidateXName(identifier):
		comp, err = s.hsmClient.FetchComponent(ctx, identifier)
	case nidErr == nil && nid >= 0:
		comp, err = s.hsmClient.FetchComponentByNID(ctx, identifier)
	case validation.ValidateMAC(identifier):
		requestMAC = identifier
		comp, err = s.componentByMAC(ctx, identifier)
	default:
		return nil, fmt.Errorf("identifier %q is not an xname, NID or MAC: %w", identifier, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("HSM lookup of %s: %w", identifier, err)
	}
	if !isSyncedNode(*comp) {
		return nil, fmt.Errorf("HSM component %s is not a compute or application node: %w", comp.ID, ErrNotFound)
	}

	interfaces, err := s.hsmClient.FindEthernetInterfaces(ctx, "ComponentID", comp.ID)
	if err != nil {
		return nil, fmt.Errorf("HSM interfaces of %s: %w", comp.ID, err)
	}
	bootMAC := bootMACs(interfaces)[comp.ID]
	if requestMAC != "" && !strings.EqualFold(bootMAC, requestMAC) {
		return nil, fmt.Errorf("MAC %s is not the boot MAC of %s: %w", requestMAC, comp.ID, ErrNotFound)
	}

	membership, err := s.hsmClient.FetchMembership(ctx, comp.ID)
	if err != nil {
		return nil, fmt.Errorf("HSM membership of %s: %w", comp.ID, err)
	}
	groups := append([]string(nil), membership.GroupLabels...)

	s.logger.Printf("Resolved node %s from HSM after a node store miss", comp.ID)
	return &v1.Node{Spec: nodeSpecFromHSM(*comp, bootMAC, groups)}, nil
}

// componentByMAC finds the component that holds a MAC address.
func (s *IntegrationService) componentByMAC(ctx context.Context, mac string) (*HSMComponent, error) {
	interfaces, err := s.hsmClient.FindEthernetInterfaces(ctx, "MACAddress", mac)
	if err != nil {
		return nil, err
	}
	for _, iface := range interfaces {
		if strings.EqualFold(iface.MACAddress, mac) && iface.ComponentID != "" {
			return s.hsmClient.FetchComponent(ctx, iface.ComponentID)
		}
	}
	return nil, ErrNotFound
}

// HealthCheck performs health checks on HSM connectivity
func (s *IntegrationService) HealthCheck(ctx context.Context) error {
	return s.hsmClient.Health(ctx)
}

// StartSyncWorker starts a background worker to periodically sync with HSM
func (s *IntegrationService) StartSyncWorker(ctx context.Context) {
	if !s.syncEnabled {
		s.logger.Printf("HSM sync disabled")
		return
	}

	s.logger.Printf("Starting HSM sync worker (interval: %v)", s.syncInterval)

	// Wait for HSM to be ready before starting sync loop
	if !s.waitForHSMReady(ctx) {
		s.logger.Printf("HSM sync worker stopped - context cancelled while waiting for HSM")
		return
	}

	ticker := time.NewTicker(s.syncInterval)
	defer ticker.Stop()

	// Do initial sync (HSM is now ready)
	if err := s.SyncNodesFromHSM(ctx); err != nil {
		s.logger.Printf("Initial HSM sync failed: %v", err)
	}

	for {
		select {
		case <-ctx.Done():
			s.logger.Printf("HSM sync worker stopped")
			return

		case <-ticker.C:
			if err := s.SyncNodesFromHSM(ctx); err != nil {
				s.logger.Printf("HSM sync failed: %v", err)
			}
		}
	}
}

// waitForHSMReady waits for HSM to become available with exponential backoff
func (s *IntegrationService) waitForHSMReady(ctx context.Context) bool {
	maxRetries := 10
	baseDelay := 2 * time.Second
	maxDelay := 2 * time.Minute

	for attempt := 0; attempt < maxRetries; attempt++ {
		// Check if HSM is ready
		healthCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := s.hsmClient.Health(healthCtx)
		cancel()

		if err == nil {
			s.logger.Printf("HSM is ready, starting sync operations")
			return true
		}

		// Calculate backoff delay with exponential increase
		delay := baseDelay * time.Duration(1<<uint(attempt))
		if delay > maxDelay {
			delay = maxDelay
		}

		s.logger.Printf("HSM not ready (attempt %d/%d): %v - retrying in %v",
			attempt+1, maxRetries, err, delay)

		// Wait with context cancellation support
		select {
		case <-ctx.Done():
			return false
		case <-time.After(delay):
			continue
		}
	}

	s.logger.Printf("HSM failed to become ready after %d attempts, continuing with limited functionality", maxRetries)
	// Continue anyway - subsequent sync attempts will log errors but won't crash
	return true
}

// GetHSMStats returns detailed HSM integration statistics
func (s *IntegrationService) GetHSMStats(ctx context.Context) (map[string]interface{}, error) {
	// Get HSM client stats directly
	hsmStats := s.hsmClient.GetStats(ctx)

	stats := map[string]interface{}{
		"hsm_integration_enabled": true,
		"hsm_client_stats":        hsmStats,
		"sync_enabled":            s.syncEnabled,
		"sync_interval":           s.syncInterval.String(),
	}

	return stats, nil
}

// GetStats returns HSM integration statistics (implements NodeProvider interface)
func (s *IntegrationService) GetStats(ctx context.Context) map[string]interface{} {
	// Get HSM client stats directly
	hsmStats := s.hsmClient.GetStats(ctx)

	stats := map[string]interface{}{
		"hsm_integration_enabled": true,
		"hsm_client_stats":        hsmStats,
		"sync_enabled":            s.syncEnabled,
		"sync_interval":           s.syncInterval.String(),
	}

	return stats
}

func stringSlicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, v := range a {
		seen[v]++
	}
	for _, v := range b {
		seen[v]--
		if seen[v] < 0 {
			return false
		}
	}
	return true
}
