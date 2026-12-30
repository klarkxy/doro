package npmpkg

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"

	"github.com/klarkxy/doro/mode"
)

const (
	npmSearchUsage   = `await npm.search(query, { size?, from?, registryId? }?) -> { query, total, from, size, truncated, items }`
	npmInfoUsage     = `await npm.info(name) -> { name, registryId, description, latestVersion, distTags, versionCount, license, type, dependencies, supported, unsupportedReason? }`
	npmVersionsUsage = `await npm.versions(name, { limit?, offset? }?) -> { name, registryId, distTags, total, offset, limit, truncated, versions }`
	npmReadmeUsage   = `await npm.readme(name, { maxBytes? }?) -> { name, registryId, content, truncated }`
	npmInstallUsage  = `await npm.install(specOrSpecs, { includeOptional? }?) -> { resolvedPackages, downloads, cacheHits, lockfile }`
	npmLockUsage     = `await npm.lock() -> { version, roots, packages }`
	npmListUsage     = `await npm.list() -> { version, directCount, packageCount, packages }`
)

// RegisterNPMModule registers the controlled `npm` host module onto reg.
func RegisterNPMModule(reg *mode.StaticRegistry, b *Bridge) error {
	if reg == nil {
		return newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", "", "registry must not be nil")
	}
	if b == nil {
		return newPkgErr(CodeInvalidSpec, ErrInvalidSpec, "", "", "", "bridge must not be nil")
	}
	return reg.RegisterModule(BuildNPMModule(b))
}

// BuildNPMModule constructs the neutral `mode.NativeModule` (`npm`) backed by Bridge.
// Zero JS engine types cross this boundary.
func BuildNPMModule(b *Bridge) mode.NativeModule {
	return mode.NativeModule{
		Name:        "npm",
		Description: "Controlled npm package discovery, SRI-verified installation, and lockfile inspection",
		Exports: map[string]any{
			"search": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "search",
				Description: npmSearchUsage,
			}, b.jsSearch),
			"info": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "info",
				Description: npmInfoUsage,
			}, b.jsInfo),
			"versions": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "versions",
				Description: npmVersionsUsage,
			}, b.jsVersions),
			"readme": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "readme",
				Description: npmReadmeUsage,
			}, b.jsReadme),
			"install": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "install",
				Description: npmInstallUsage,
			}, b.jsInstall),
			"lock": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "lock",
				Description: npmLockUsage,
			}, b.jsLock),
			"list": mode.NewHostFunc(mode.HostFuncOptions{
				Name:        "list",
				Description: npmListUsage,
			}, b.jsList),
		},
		Discover: func() []mode.Operation {
			return []mode.Operation{
				{Name: "search", Summary: npmSearchUsage},
				{Name: "info", Summary: npmInfoUsage},
				{Name: "versions", Summary: npmVersionsUsage},
				{Name: "readme", Summary: npmReadmeUsage},
				{Name: "install", Summary: npmInstallUsage},
				{Name: "lock", Summary: npmLockUsage},
				{Name: "list", Summary: npmListUsage},
			}
		},
	}
}

func (b *Bridge) jsSearch(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: npm.search(query, opts?) requires a query string", mode.ErrInvalidArgument)
	}
	query, ok := args[0].(string)
	if !ok || strings.TrimSpace(query) == "" {
		return nil, fmt.Errorf("%w: npm.search query must be a non-empty string", mode.ErrInvalidArgument)
	}
	var opts SearchOptions
	if len(args) >= 2 && args[1] != nil {
		m, ok := args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: npm.search opts must be an object", mode.ErrInvalidArgument)
		}
		if v, has := m["size"]; has && v != nil {
			n, err := parseJSInt(v, "size")
			if err != nil {
				return nil, err
			}
			opts.Size = n
		}
		if v, has := m["from"]; has && v != nil {
			n, err := parseJSInt(v, "from")
			if err != nil {
				return nil, err
			}
			opts.From = n
		}
		if v, has := m["registryId"]; has && v != nil {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("%w: registryId must be a string", mode.ErrInvalidArgument)
			}
			opts.RegistryID = s
		}
	}
	res, err := b.Search(ctx, query, opts)
	if err != nil {
		return nil, err
	}
	items := make([]any, 0, len(res.Items))
	for _, it := range res.Items {
		items = append(items, map[string]any{
			"name":        it.Name,
			"version":     it.Version,
			"description": it.Description,
		})
	}
	return map[string]any{
		"query":     res.Query,
		"total":     res.Total,
		"from":      res.From,
		"size":      res.Size,
		"truncated": res.Truncated,
		"items":     items,
	}, nil
}

func (b *Bridge) jsInfo(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: npm.info(name) requires a package name", mode.ErrInvalidArgument)
	}
	name, ok := args[0].(string)
	if !ok || strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("%w: npm.info name must be a non-empty string", mode.ErrInvalidArgument)
	}
	info, err := b.Info(ctx, name)
	if err != nil {
		return nil, err
	}
	out := map[string]any{
		"name":          info.Name,
		"registryId":    info.RegistryID,
		"description":   info.Description,
		"latestVersion": info.LatestVersion,
		"distTags":      stringMapToAny(info.DistTags),
		"versionCount":  info.VersionCount,
		"license":       info.License,
		"type":          info.Type,
		"dependencies":  stringMapToAny(info.Dependencies),
		"supported":     info.Supported,
	}
	if info.Unsupported != "" {
		out["unsupportedReason"] = info.Unsupported
	}
	return out, nil
}

func (b *Bridge) jsVersions(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: npm.versions(name, opts?) requires a package name", mode.ErrInvalidArgument)
	}
	name, ok := args[0].(string)
	if !ok || strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("%w: npm.versions name must be a non-empty string", mode.ErrInvalidArgument)
	}
	var opts VersionsOptions
	if len(args) >= 2 && args[1] != nil {
		m, ok := args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: npm.versions opts must be an object", mode.ErrInvalidArgument)
		}
		if v, has := m["limit"]; has && v != nil {
			n, err := parseJSInt(v, "limit")
			if err != nil {
				return nil, err
			}
			opts.Limit = n
		}
		if v, has := m["offset"]; has && v != nil {
			n, err := parseJSInt(v, "offset")
			if err != nil {
				return nil, err
			}
			opts.Offset = n
		}
	}
	res, err := b.Versions(ctx, name, opts)
	if err != nil {
		return nil, err
	}
	vers := make([]any, 0, len(res.Versions))
	for _, v := range res.Versions {
		vers = append(vers, v)
	}
	return map[string]any{
		"name":       res.Name,
		"registryId": res.RegistryID,
		"distTags":   stringMapToAny(res.DistTags),
		"total":      res.Total,
		"offset":     res.Offset,
		"limit":      res.Limit,
		"truncated":  res.Truncated,
		"versions":   vers,
	}, nil
}

func (b *Bridge) jsReadme(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: npm.readme(name, opts?) requires a package name", mode.ErrInvalidArgument)
	}
	name, ok := args[0].(string)
	if !ok || strings.TrimSpace(name) == "" {
		return nil, fmt.Errorf("%w: npm.readme name must be a non-empty string", mode.ErrInvalidArgument)
	}
	maxBytes := 0
	if len(args) >= 2 && args[1] != nil {
		m, ok := args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: npm.readme opts must be an object", mode.ErrInvalidArgument)
		}
		if v, has := m["maxBytes"]; has && v != nil {
			n, err := parseJSInt(v, "maxBytes")
			if err != nil {
				return nil, err
			}
			maxBytes = n
		}
	}
	res, err := b.Readme(ctx, name, maxBytes)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"name":       res.Name,
		"registryId": res.RegistryID,
		"content":    res.Content,
		"truncated":  res.Truncated,
	}, nil
}

func (b *Bridge) jsInstall(ctx context.Context, args []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(args) < 1 {
		return nil, fmt.Errorf("%w: npm.install(specOrSpecs, opts?) requires at least one package spec", mode.ErrInvalidArgument)
	}
	rawSpecs, err := parseRawSpecs(args[0])
	if err != nil {
		return nil, err
	}
	specs := make([]PackageSpec, 0, len(rawSpecs))
	for _, raw := range rawSpecs {
		sp, pErr := ParsePackageSpec(raw)
		if pErr != nil {
			return nil, b.redactErr(pErr)
		}
		specs = append(specs, sp)
	}
	var opts InstallOptions
	if len(args) >= 2 && args[1] != nil {
		m, ok := args[1].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: npm.install opts must be an object", mode.ErrInvalidArgument)
		}
		if v, has := m["includeOptional"]; has && v != nil {
			flag, ok := v.(bool)
			if !ok {
				return nil, fmt.Errorf("%w: includeOptional must be a boolean", mode.ErrInvalidArgument)
			}
			opts.IncludeOptional = flag
		}
	}
	res, err := b.Install(ctx, specs, opts)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"resolvedPackages": res.Stats.ResolvedPackages,
		"downloads":        res.Stats.Downloads,
		"cacheHits":        res.Stats.CacheHits,
		"lockfile":         lockSummaryToJS(res.Lockfile.Summary()),
	}, nil
}

func (b *Bridge) jsLock(ctx context.Context, _ []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := MarshalLockfile(b.Lockfile())
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (b *Bridge) jsList(ctx context.Context, _ []any) (any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return lockSummaryToJS(b.ListInstalled()), nil
}

func lockSummaryToJS(sum LockfileSummary) map[string]any {
	pkgs := make([]any, 0, len(sum.Packages))
	for _, p := range sum.Packages {
		pkgs = append(pkgs, map[string]any{
			"instanceId": p.InstanceID,
			"name":       p.Name,
			"version":    p.Version,
			"registryId": p.RegistryID,
			"integrity":  p.Integrity,
			"direct":     p.Direct,
		})
	}
	return map[string]any{
		"version":      sum.Version,
		"directCount":  sum.DirectCount,
		"packageCount": sum.PackageCount,
		"packages":     pkgs,
	}
}

func parseRawSpecs(v any) ([]string, error) {
	switch x := v.(type) {
	case string:
		if strings.TrimSpace(x) == "" {
			return nil, fmt.Errorf("%w: package spec must be non-empty", mode.ErrInvalidArgument)
		}
		return []string{x}, nil
	case []any:
		if len(x) == 0 {
			return nil, fmt.Errorf("%w: package specs array must not be empty", mode.ErrInvalidArgument)
		}
		out := make([]string, 0, len(x))
		for _, item := range x {
			s, ok := item.(string)
			if !ok || strings.TrimSpace(s) == "" {
				return nil, fmt.Errorf("%w: each package spec must be a non-empty string", mode.ErrInvalidArgument)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%w: npm.install first argument must be a string or string[]", mode.ErrInvalidArgument)
	}
}

const (
	maxSafeJSInt = int64(1)<<53 - 1
	minSafeJSInt = -maxSafeJSInt
)

func parseJSInt(v any, field string) (int, error) {
	return parseJSIntWithBounds(v, field, int64(math.MinInt), int64(math.MaxInt))
}

func parseJSIntWithBounds(v any, field string, minVal, maxVal int64) (int, error) {
	switch n := v.(type) {
	case int:
		n64 := int64(n)
		if n64 < minVal || n64 > maxVal || n64 < minSafeJSInt || n64 > maxSafeJSInt {
			return 0, fmt.Errorf("%w: %s out of integer range", mode.ErrInvalidArgument, field)
		}
		return n, nil
	case int64:
		if n < minVal || n > maxVal || n < minSafeJSInt || n > maxSafeJSInt {
			return 0, fmt.Errorf("%w: %s out of integer range", mode.ErrInvalidArgument, field)
		}
		return int(n), nil
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, fmt.Errorf("%w: %s must be an integer", mode.ErrInvalidArgument, field)
		}
		if n < float64(minSafeJSInt) || n > float64(maxSafeJSInt) {
			return 0, fmt.Errorf("%w: %s out of integer range", mode.ErrInvalidArgument, field)
		}
		n64 := int64(n)
		if n64 < minVal || n64 > maxVal {
			return 0, fmt.Errorf("%w: %s out of integer range", mode.ErrInvalidArgument, field)
		}
		return int(n64), nil
	default:
		return 0, fmt.Errorf("%w: %s must be an integer", mode.ErrInvalidArgument, field)
	}
}

func stringMapToAny(in map[string]string) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
