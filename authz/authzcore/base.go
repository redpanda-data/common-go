// Copyright 2026 Redpanda Data, Inc.
//
// Use of this software is governed by the Business Source License
// included in the file licenses/BSL.md
//
// As of the Change Date specified in that file, in accordance with
// the Business Source License, use of this software will be governed
// by the Apache License, Version 2.0

// Package authzcore provides the shared authorization base that
// protocol-specific adapters (grpcauthz, connectauthz) wrap.
package authzcore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"

	commonv1 "buf.build/gen/go/redpandadata/common/protocolbuffers/go/redpanda/api/common/v1"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	otelcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/reflect/protoregistry"
	"google.golang.org/protobuf/types/descriptorpb"

	"github.com/redpanda-data/common-go/authz"
)

// PolicyWatchFunc loads the initial policy and watches for changes.
// It returns the initial policy, an unwatch function, and any error.
// The callback is invoked on policy changes after the initial load.
// This matches the signature of [loader.WatchPolicyFile].
type PolicyWatchFunc func(callback func(authz.Policy, error)) (authz.Policy, func() error, error)

// StaticPolicy wraps a static [authz.Policy] into a [PolicyWatchFunc] that returns
// the policy immediately with no file watching. Useful for tests and
// configurations where hot-reloading is not needed.
func StaticPolicy(p authz.Policy) PolicyWatchFunc {
	return func(_ func(authz.Policy, error)) (authz.Policy, func() error, error) {
		return p, func() error { return nil }, nil
	}
}

// MethodAuthz holds the resolved authorization info for a gRPC/Connect method.
// For single-resource RPCs, Auth is populated directly.
// For collection RPCs (List), Collection is populated and Auth points to Collection.Each.
//
// When CollectionOnly is true, the interceptor skips the pre-call permission
// check and defers to per-item filtering via FilterCollection. When both
// method_authorization and collection_authorization are set on the same RPC,
// CollectionOnly is false — the pre-call check runs AND the response is filtered.
type MethodAuthz struct {
	// Auth is the per-method authorization from the proto annotation.
	Auth *commonv1.MethodAuthorization
	// Collection is set for List RPCs with collection_authorization.
	Collection *commonv1.CollectionAuthorization
	// CollectionOnly is true when only collection_authorization is set
	// (no method_authorization). The pre-call check is skipped.
	CollectionOnly bool
	// Skip is set when the method has skip: true in method_authorization.
	// The interceptor passes through without any permission check.
	Skip bool
}

// DenialKind classifies authorization failures.
type DenialKind int

const (
	// DenialUnknown is the zero value and should not be used.
	DenialUnknown DenialKind = iota
	// DenialUnknownMethod indicates no annotation was found for the method.
	DenialUnknownMethod
	// DenialEmptyResourceID indicates a required resource ID was empty.
	DenialEmptyResourceID
	// DenialForbidden indicates the principal lacks the required permission.
	DenialForbidden
	// DenialInvalidResourceID indicates a resource ID that is not a single
	// path segment (see [authz.IsPathSegment]), so would name another
	// resource.
	DenialInvalidResourceID
	// DenialInvalidResourceType indicates a resource type, chosen by the
	// caller's code rather than the request, that is not a path of literal
	// segments (see [authz.IsResourcePath]): a bug in the caller.
	DenialInvalidResourceType
)

// Denial is a structured authorization failure returned by CheckAccess.
type Denial struct {
	Kind         DenialKind
	Method       string
	Message      string
	Permission   string
	Principal    authz.PrincipalID
	ResourceType string
	ResourceID   string
}

// DenialErrorInfo builds an [errdetails.ErrorInfo] from a Denial.
// Used by transport adapters to attach structured error details.
func DenialErrorInfo(domain, reason string, d *Denial) *errdetails.ErrorInfo {
	md := make(map[string]string)
	if d.Method != "" {
		md["method"] = d.Method
	}
	if d.Permission != "" {
		md["permission"] = d.Permission
	}
	if d.Principal != "" {
		md["principal"] = string(d.Principal)
	}
	if d.ResourceType != "" {
		md["resource_type"] = d.ResourceType
	}
	if d.ResourceID != "" {
		md["resource_id"] = d.ResourceID
	}
	return &errdetails.ErrorInfo{
		Reason:   reason,
		Domain:   domain,
		Metadata: md,
	}
}

// Config configures the authorization base.
type Config struct {
	// Logger for authorization events. If nil, slog.Default() is used.
	Logger *slog.Logger
	// ResourceName is the base scope path for policy evaluation,
	// e.g. "organizations/{org}/resourcegroups/{rg}/dataplanes/{dp}".
	ResourceName authz.ResourceName
	// PolicyWatch loads the initial policy and watches for changes, hot-reloading
	// automatically. Call [Base.Close] to stop watching.
	// Use [authz.StaticPolicy] to wrap a static policy when hot-reloading is not needed.
	PolicyWatch PolicyWatchFunc
	// Domain is the error domain for structured error details (e.g. "redpanda.com").
	// Defaults to "redpanda.com" if empty.
	Domain string
	// Files is the proto file registry used to resolve method annotations.
	// Defaults to protoregistry.GlobalFiles if nil.
	Files *protoregistry.Files
	// SkipPrefixes is a list of method/procedure prefixes that bypass
	// authorization entirely (e.g. "/grpc.health.v1.Health/", "/grpc.reflection.").
	SkipPrefixes []string
	// TracerProvider is the OpenTelemetry tracer provider for authorization spans.
	// Defaults to the global provider if nil.
	TracerProvider trace.TracerProvider
	// ExtraPermissions are permissions no method annotation declares, which
	// callers check themselves with [Base.CheckResource]. They are compiled
	// into the policy alongside the annotated ones; a permission in neither
	// is always denied.
	ExtraPermissions []authz.PermissionName
}

// Base is the shared authorization core. It owns the policy state,
// proto annotation cache, and policy watcher lifecycle. Transport
// adapters (grpcauthz, connectauthz) wrap it to provide protocol-specific
// interceptors.
type Base struct {
	logger         *slog.Logger
	resourcePolicy atomic.Pointer[authz.ResourcePolicy]
	allPerms       []authz.PermissionName
	resourceName   authz.ResourceName
	domain         string
	files          *protoregistry.Files
	skipPrefixes   []string
	tracer         trace.Tracer
	closeOnce      sync.Once
	unwatch        func() error

	// authzCache caches proto descriptor lookups: fullMethod -> *MethodAuthz.
	authzCache sync.Map
}

// New creates a new authorization base.
//
// Required permissions are read from proto method annotations:
//   - redpanda.api.common.v1.method_authorization (with resource scoping)
//   - redpanda.api.common.v1.required_permission (simple permission string)
//
// Methods without annotations are denied (fail-closed).
func New(cfg Config) (*Base, error) {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}

	files := cfg.Files
	if files == nil {
		files = protoregistry.GlobalFiles
	}

	tp := cfg.TracerProvider
	if tp == nil {
		tp = otel.GetTracerProvider()
	}

	allPerms := discoverAllPermissions(files, cfg.ExtraPermissions)

	if cfg.PolicyWatch == nil {
		return nil, errors.New("PolicyWatch is required (use authz.StaticPolicy for a fixed policy)")
	}

	var (
		policy  authz.Policy
		unwatch func() error
		bptr    *Base
	)
	{
		var err error
		policy, unwatch, err = cfg.PolicyWatch(func(p authz.Policy, watchErr error) {
			if watchErr != nil {
				logger.Error("Failed to reload authorization policy", "error", watchErr)
				return
			}
			if swapErr := bptr.SwapPolicy(p); swapErr != nil {
				logger.Error("Failed to apply reloaded authorization policy", "error", swapErr)
				return
			}
			logger.Info("Authorization policy reloaded",
				"roles", len(p.Roles),
				"bindings", len(p.Bindings))
		})
		if err != nil {
			return nil, fmt.Errorf("failed to load policy: %w", err)
		}
	}

	rp, err := authz.NewResourcePolicy(policy, cfg.ResourceName, allPerms)
	if err != nil {
		if unwatch != nil {
			_ = unwatch()
		}
		return nil, fmt.Errorf("failed to create resource policy: %w", err)
	}

	domain := cfg.Domain
	if domain == "" {
		domain = "redpanda.com"
	}

	b := &Base{
		logger:       logger,
		allPerms:     allPerms,
		resourceName: cfg.ResourceName,
		domain:       domain,
		files:        files,
		skipPrefixes: cfg.SkipPrefixes,
		tracer:       tp.Tracer("github.com/redpanda-data/common-go/authz"),
		unwatch:      unwatch,
	}
	b.resourcePolicy.Store(rp)
	bptr = b

	logger.Info("Authorization interceptor initialized",
		"resource", string(cfg.ResourceName),
		"permissions", len(allPerms),
		"roles", len(policy.Roles),
		"bindings", len(policy.Bindings))

	return b, nil
}

// Domain returns the error domain for structured error details.
func (b *Base) Domain() string {
	return b.domain
}

// SwapPolicy replaces the active policy. Safe for concurrent use.
// On error, the previous policy remains in effect.
func (b *Base) SwapPolicy(p authz.Policy) error {
	rp, err := authz.NewResourcePolicy(p, b.resourceName, b.allPerms)
	if err != nil {
		return fmt.Errorf("failed to create resource policy: %w", err)
	}
	b.resourcePolicy.Store(rp)
	return nil
}

// Close stops the policy file watcher if one was configured.
// Safe to call multiple times.
func (b *Base) Close() error {
	var err error
	b.closeOnce.Do(func() {
		if b.unwatch != nil {
			err = b.unwatch()
		}
	})
	return err
}

// ShouldSkip returns true if the method matches a configured skip prefix.
func (b *Base) ShouldSkip(method string) bool {
	for _, prefix := range b.skipPrefixes {
		if strings.HasPrefix(method, prefix) {
			return true
		}
	}
	return false
}

// CheckAccess is the shared authorization core used by both gRPC and Connect
// interceptors. It returns nil on success, or a *Denial on failure.
// The ma parameter may be nil (looked up externally to allow reuse).
func (b *Base) CheckAccess(ctx context.Context, method string, principal authz.PrincipalID, ma *MethodAuthz, reqMsg any) *Denial {
	if ma == nil {
		b.logger.Warn("Authorization denied",
			"method", method,
			"principal", string(principal),
			"reason", "unknown_method")
		return &Denial{Kind: DenialUnknownMethod, Method: method, Principal: principal, Message: fmt.Sprintf("unknown method %s", method)}
	}
	if ma.Skip {
		b.logger.Info("Authorization skipped",
			"method", method)
		return nil
	}

	// Collection-only methods skip the pre-call check. The principal may only
	// have permission on specific resources, not at the parent level. The
	// response is filtered per-item by FilterCollection after the call.
	// When both method_authorization and collection_authorization are present,
	// CollectionOnly is false and the pre-call check runs.
	if ma.CollectionOnly {
		b.logger.Info("Authorization deferred to collection filter",
			"method", method,
			"principal", string(principal))
		return nil
	}

	perm := ma.Auth.GetPermission()

	_, span := b.tracer.Start(ctx, "authz.check",
		trace.WithAttributes(
			attribute.String("rp.authz.principal", string(principal)),
			attribute.String("rp.authz.permission", perm),
			attribute.String("rp.authz.method", method),
		),
	)
	defer span.End()

	var resourceID string
	if cel := ma.Auth.GetIdGetterCel(); cel != "" {
		resourceID = evalFieldPath(reqMsg, cel)
		if resourceID == "" {
			span.SetAttributes(attribute.String("rp.authz.decision", "denied"))
			span.SetStatus(otelcodes.Error, "empty resource ID")
			b.logger.Warn("Authorization denied",
				"method", method,
				"principal", string(principal),
				"permission", perm,
				"reason", "empty_resource_id",
				"id_getter_cel", cel)
			return &Denial{
				Kind:         DenialEmptyResourceID,
				Method:       method,
				Message:      "resource ID is required",
				Permission:   perm,
				Principal:    principal,
				ResourceType: ma.Auth.GetResourceType(),
			}
		}
		span.SetAttributes(
			attribute.String("rp.authz.resource_type", ma.Auth.GetResourceType()),
			attribute.String("rp.authz.resource_id", resourceID),
		)
		if d := b.checkResourceName(span, method, principal, perm, ma.Auth.GetResourceType(), resourceID); d != nil {
			return d
		}
	}

	rp := b.resourcePolicy.Load()
	var authorizer authz.Authorizer
	if resourceID != "" {
		authorizer = rp.SubResourceAuthorizer(authz.ResourceType(ma.Auth.GetResourceType()), authz.ResourceID(resourceID), authz.PermissionName(perm))
	} else {
		authorizer = rp.Authorizer(authz.PermissionName(perm))
	}

	if !authorizer.Check(principal) {
		span.SetAttributes(attribute.String("rp.authz.decision", "denied"))
		span.SetStatus(otelcodes.Error, "permission denied")
		b.logger.Warn("Authorization denied",
			"method", method,
			"principal", string(principal),
			"permission", perm,
			"resource_type", ma.Auth.GetResourceType(),
			"resource_id", resourceID,
			"reason", "forbidden")
		return &Denial{
			Kind:         DenialForbidden,
			Method:       method,
			Message:      fmt.Sprintf("principal %s lacks permission %s", principal, perm),
			Permission:   perm,
			Principal:    principal,
			ResourceType: ma.Auth.GetResourceType(),
			ResourceID:   b.qualifiedResourceID(ma.Auth.GetResourceType(), resourceID),
		}
	}

	span.SetAttributes(attribute.String("rp.authz.decision", "granted"))
	b.logger.Info("Authorization granted",
		"method", method,
		"principal", string(principal),
		"permission", perm)
	return nil
}

// CheckResource checks principal for perm on the child resourceType/resourceID
// of the base resource, as [Base.CheckAccess] does for an annotated method that
// names one resource. It is for checks a handler makes itself, such as on each
// of several resources a request refers to, which a method annotation (one
// resource per call) cannot express. perm must be in [Config.ExtraPermissions]
// or a method annotation; any other permission is denied.
func (b *Base) CheckResource(ctx context.Context, principal authz.PrincipalID, resourceType authz.ResourceType, resourceID authz.ResourceID, perm authz.PermissionName) *Denial {
	_, span := b.tracer.Start(ctx, "authz.check_resource",
		trace.WithAttributes(
			attribute.String("rp.authz.principal", string(principal)),
			attribute.String("rp.authz.permission", string(perm)),
			attribute.String("rp.authz.resource_type", string(resourceType)),
			attribute.String("rp.authz.resource_id", string(resourceID)),
		),
	)
	defer span.End()

	if resourceID == "" {
		span.SetAttributes(attribute.String("rp.authz.decision", "denied"))
		span.SetStatus(otelcodes.Error, "empty resource ID")
		b.logger.Warn("Authorization denied",
			"principal", string(principal),
			"permission", string(perm),
			"resource_type", string(resourceType),
			"reason", "empty_resource_id")
		return &Denial{
			Kind:         DenialEmptyResourceID,
			Message:      "resource ID is required",
			Permission:   string(perm),
			Principal:    principal,
			ResourceType: string(resourceType),
		}
	}
	if d := b.checkResourceName(span, "", principal, string(perm), string(resourceType), string(resourceID)); d != nil {
		return d
	}

	if !b.resourcePolicy.Load().SubResourceAuthorizer(resourceType, resourceID, perm).Check(principal) {
		span.SetAttributes(attribute.String("rp.authz.decision", "denied"))
		span.SetStatus(otelcodes.Error, "permission denied")
		b.logger.Warn("Authorization denied",
			"principal", string(principal),
			"permission", string(perm),
			"resource_type", string(resourceType),
			"resource_id", string(resourceID),
			"reason", "forbidden")
		return &Denial{
			Kind:         DenialForbidden,
			Message:      fmt.Sprintf("principal %s lacks permission %s", principal, perm),
			Permission:   string(perm),
			Principal:    principal,
			ResourceType: string(resourceType),
			ResourceID:   b.qualifiedResourceID(string(resourceType), string(resourceID)),
		}
	}

	span.SetAttributes(attribute.String("rp.authz.decision", "granted"))
	b.logger.Info("Authorization granted",
		"principal", string(principal),
		"permission", string(perm),
		"resource_type", string(resourceType),
		"resource_id", string(resourceID))
	return nil
}

// FilterCollection removes items from a response collection that the principal
// lacks permission for. Returns an error if the collection annotation is
// misconfigured (fail-closed: caller must not return the unfiltered response).
func (b *Base) FilterCollection(ma *MethodAuthz, principal authz.PrincipalID, resp any) error {
	if ma.Collection == nil || ma.Collection.GetEach() == nil {
		return errors.New("authz: FilterCollection called on non-collection method")
	}

	msg, ok := resp.(proto.Message)
	if !ok {
		return errors.New("authz: response is not a proto.Message")
	}

	each := ma.Collection.GetEach()
	collCEL := ma.Collection.GetCollectionGetterCel()
	idCEL := each.GetIdGetterCel()

	collField := strings.TrimPrefix(collCEL, "response.")
	if collField == collCEL || collField == "" {
		return fmt.Errorf("authz: invalid collection_getter_cel %q (must start with 'response.')", collCEL)
	}

	idField := strings.TrimPrefix(idCEL, "each.")
	if idField == idCEL || idField == "" {
		return fmt.Errorf("authz: invalid each.id_getter_cel %q (must start with 'each.')", idCEL)
	}

	refl := msg.ProtoReflect()
	fd := refl.Descriptor().Fields().ByName(protoreflect.Name(collField))
	if fd == nil {
		return fmt.Errorf("authz: response has no field %q", collField)
	}
	if !fd.IsList() {
		return fmt.Errorf("authz: response field %q is not a repeated field", collField)
	}

	perm := authz.PermissionName(each.GetPermission())
	resType := authz.ResourceType(each.GetResourceType())
	if !authz.IsResourcePath(string(resType)) {
		return fmt.Errorf("authz: invalid each.resource_type %q (must be a path of non-empty segments, none of them . or ..)", resType)
	}
	rp := b.resourcePolicy.Load()
	list := refl.Mutable(fd).List()

	var kept []protoreflect.Value
	for i := range list.Len() {
		item := list.Get(i)
		itemRefl := item.Message()
		idFd := itemRefl.Descriptor().Fields().ByName(protoreflect.Name(idField))
		if idFd == nil {
			return fmt.Errorf("authz: collection item has no field %q", idField)
		}
		resourceID := fmt.Sprint(itemRefl.Get(idFd).Interface())
		if !b.checkableCollectionItemID(principal, perm, resType, resourceID) {
			continue
		}

		authorizer := rp.SubResourceAuthorizer(resType, authz.ResourceID(resourceID), perm)
		if authorizer.Check(principal) {
			kept = append(kept, item)
		}
	}

	list.Truncate(0)
	for _, v := range kept {
		list.Append(v)
	}

	return nil
}

// LookupMethodAuthz resolves a gRPC full method name to its authorization info.
// Results are cached. Returns nil if no annotation found.
func (b *Base) LookupMethodAuthz(fullMethod string) *MethodAuthz {
	if v, ok := b.authzCache.Load(fullMethod); ok {
		if ma, ok := v.(*MethodAuthz); ok {
			return ma
		}
		return nil
	}
	ma := b.resolveMethodAuthz(fullMethod)
	b.authzCache.Store(fullMethod, ma)
	return ma
}

// qualifiedResourceID names the child resource for a denial. It joins the
// parts as they are rather than with [authz.ResourceName.Child], which cleans
// the path: a denial must name the resource the caller asked for.
func (b *Base) qualifiedResourceID(resourceType, resourceID string) string {
	if resourceType == "" || resourceID == "" {
		return resourceID
	}
	return string(b.resourceName) + "/" + resourceType + "/" + resourceID
}

// checkableCollectionItemID reports whether a collection item's ID can be
// checked. An item without one is dropped quietly; one whose ID is not a
// single path segment is dropped with a warning, since the service returned
// an ID it would refuse to check.
func (b *Base) checkableCollectionItemID(principal authz.PrincipalID, perm authz.PermissionName, resType authz.ResourceType, resourceID string) bool {
	if resourceID == "" {
		return false
	}
	if !authz.IsPathSegment(resourceID) {
		b.logger.Warn("Authorization filtered out a collection item with an invalid resource ID",
			"principal", string(principal),
			"permission", string(perm),
			"resource_type", string(resType),
			"resource_id", resourceID,
			"reason", "invalid_resource_id")
		return false
	}
	return true
}

// checkResourceName denies a resource ID that is not a single path segment, or
// a type that is not a path of them, which would name a resource other than
// the one checked. Either
// means a caller is broken -- the type always, since the caller's code picks
// it -- so both are logged, the type at Error.
func (b *Base) checkResourceName(span trace.Span, method string, principal authz.PrincipalID, perm, resourceType, resourceID string) *Denial {
	var kind DenialKind
	var reason string
	switch {
	case !authz.IsResourcePath(resourceType):
		kind, reason = DenialInvalidResourceType, "invalid_resource_type"
		b.logger.Error("Authorization denied: the caller passed an invalid resource type",
			"method", method,
			"principal", string(principal),
			"permission", perm,
			"resource_type", resourceType,
			"resource_id", resourceID,
			"reason", reason)
	case !authz.IsPathSegment(resourceID):
		kind, reason = DenialInvalidResourceID, "invalid_resource_id"
		b.logger.Warn("Authorization denied: the caller passed an invalid resource ID",
			"method", method,
			"principal", string(principal),
			"permission", perm,
			"resource_type", resourceType,
			"resource_id", resourceID,
			"reason", reason)
	default:
		return nil
	}
	span.SetAttributes(attribute.String("rp.authz.decision", "denied"))
	span.SetStatus(otelcodes.Error, reason)
	return &Denial{
		Kind:         kind,
		Method:       method,
		Message:      "resource ID must be a single path segment, and the type a path of them",
		Permission:   perm,
		Principal:    principal,
		ResourceType: resourceType,
		ResourceID:   resourceID,
	}
}

func (b *Base) resolveMethodAuthz(fullMethod string) *MethodAuthz {
	parts := strings.Split(strings.TrimPrefix(fullMethod, "/"), "/")
	if len(parts) != 2 {
		return nil
	}

	desc, err := b.files.FindDescriptorByName(protoreflect.FullName(parts[0]))
	if err != nil || desc == nil {
		return nil
	}

	svc, ok := desc.(protoreflect.ServiceDescriptor)
	if !ok {
		return nil
	}

	method := svc.Methods().ByName(protoreflect.Name(parts[1]))
	if method == nil {
		return nil
	}

	opts := method.Options()
	if opts == nil {
		return nil
	}
	methodOpts, ok := opts.(*descriptorpb.MethodOptions)
	if !ok || methodOpts == nil {
		return nil
	}

	return extractMethodAuthz(methodOpts)
}

func extractMethodAuthz(methodOpts *descriptorpb.MethodOptions) *MethodAuthz {
	var result *MethodAuthz

	if ext := proto.GetExtension(methodOpts, commonv1.E_MethodAuthorization); ext != nil {
		if ma, ok := ext.(*commonv1.MethodAuthorization); ok && ma != nil {
			if ma.GetSkip() {
				return &MethodAuthz{Skip: true}
			}
			if ma.GetPermission() != "" {
				result = &MethodAuthz{Auth: ma}
			}
		}
	}

	if ext := proto.GetExtension(methodOpts, commonv1.E_CollectionAuthorization); ext != nil {
		if ca, ok := ext.(*commonv1.CollectionAuthorization); ok && ca != nil && ca.GetEach() != nil && ca.GetEach().GetPermission() != "" {
			if result != nil {
				// Both present: pre-call check via method_authorization,
				// post-call filter via collection_authorization.
				result.Collection = ca
			} else {
				// Collection only: skip pre-call check, filter post-call.
				result = &MethodAuthz{Auth: ca.GetEach(), Collection: ca, CollectionOnly: true}
			}
		}
	}

	if result != nil {
		return result
	}

	if ext := proto.GetExtension(methodOpts, commonv1.E_RequiredPermission); ext != nil {
		if perms, ok := ext.([]string); ok && len(perms) > 0 {
			return &MethodAuthz{Auth: &commonv1.MethodAuthorization{Permission: perms[0]}}
		}
	}

	return nil
}

// evalFieldPath evaluates a dotted field path on a proto message to extract
// a string value. Handles the common "request.<field>.<field>" pattern used
// in id_getter_cel annotations.
func evalFieldPath(req any, celExpr string) string {
	path := strings.TrimPrefix(celExpr, "request.")
	if path == celExpr {
		return ""
	}

	msg, ok := req.(proto.Message)
	if !ok {
		return ""
	}

	refl := msg.ProtoReflect()
	for _, fieldName := range strings.Split(path, ".") {
		fd := refl.Descriptor().Fields().ByName(protoreflect.Name(fieldName))
		if fd == nil {
			return ""
		}
		val := refl.Get(fd)
		if fd.Kind() == protoreflect.MessageKind {
			refl = val.Message()
			continue
		}
		return fmt.Sprint(val.Interface())
	}
	return ""
}

func discoverAllPermissions(files *protoregistry.Files, extra []authz.PermissionName) []authz.PermissionName {
	seen := make(map[authz.PermissionName]struct{})
	var perms []authz.PermissionName

	add := func(p string) {
		pn := authz.PermissionName(p)
		if _, ok := seen[pn]; !ok && p != "" {
			seen[pn] = struct{}{}
			perms = append(perms, pn)
		}
	}
	for _, p := range extra {
		add(string(p))
	}

	files.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		services := fd.Services()
		for i := range services.Len() {
			svc := services.Get(i)
			methods := svc.Methods()
			for j := range methods.Len() {
				collectMethodPermissions(methods.Get(j), add)
			}
		}
		return true
	})

	return perms
}

func collectMethodPermissions(method protoreflect.MethodDescriptor, add func(string)) {
	opts := method.Options()
	if opts == nil {
		return
	}
	methodOpts, ok := opts.(*descriptorpb.MethodOptions)
	if !ok || methodOpts == nil {
		return
	}

	if ext := proto.GetExtension(methodOpts, commonv1.E_MethodAuthorization); ext != nil {
		if ma, ok := ext.(*commonv1.MethodAuthorization); ok && ma != nil {
			add(ma.GetPermission())
		}
	}

	if ext := proto.GetExtension(methodOpts, commonv1.E_CollectionAuthorization); ext != nil {
		if ca, ok := ext.(*commonv1.CollectionAuthorization); ok && ca != nil && ca.GetEach() != nil {
			add(ca.GetEach().GetPermission())
		}
	}

	if ext := proto.GetExtension(methodOpts, commonv1.E_RequiredPermission); ext != nil {
		if strs, ok := ext.([]string); ok {
			for _, s := range strs {
				add(s)
			}
		}
	}
}
