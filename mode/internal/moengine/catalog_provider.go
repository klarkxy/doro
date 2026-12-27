package moengine

import (
	"slices"
	"strings"

	"github.com/klarkxy/doro/mode/internal/modules"
)

func reservedSource(source string) bool {
	switch source {
	case "builtin", "function", "module", "package":
		return true
	}
	return false
}

func (c *catalogIndex) collectOperations(module int, name string, ops []modules.Operation, start catalogCursor) bool {
	if start.at >= len(ops) {
		return true
	}
	// Keep the common case and unbounded off-loop enumeration streaming.
	if !c.bounded || start.at == 0 && start.span == 0 && len(ops) <= min(maxCatalogItems-len(c.items), maxCatalogScan-c.scanned) {
		for _, op := range ops {
			if c.stop(module, "op", 0) {
				return false
			}
			if !reservedSource(op.Source) {
				c.add(name, op)
			}
		}
		return true
	}

	// Use the remaining raw budget. If the item limit cuts through this
	// range, replay exactly that range next time even though preceding
	// modules no longer take up space. Read a fresh snapshot every time.
	span := maxCatalogScan - c.scanned
	if start.span > 0 {
		span = min(span, start.span)
	}
	span = min(span, len(ops)-start.at)
	end := start.at + span
	c.scanned += span
	q := strings.ToLower(strings.TrimSpace(c.query))
	terms := strings.Fields(q)
	var hits []catalogHit
	for i := start.at; i < end; i++ {
		if c.canceled() {
			return false
		}
		op := ops[i]
		if reservedSource(op.Source) {
			continue
		}
		item, ok := c.candidate(name, op)
		if !ok {
			continue
		}
		if rank := matchRank(item, c.query, q, terms); rank > 0 {
			hits = append(hits, catalogHit{
				i: i, rank: rank, priority: item.Priority, id: item.ID, status: item.Status,
				preview: strings.Clone(trimToUTF8Bytes(item.Summary, searchPreviewBytes)),
			})
		}
	}
	// Sort references only. Never reorder provider-owned metadata or keep
	// more than maxCatalogItems materialized operations in the VM index.
	if c.canceled() {
		return false
	}
	// Keep provider-owned metadata untouched. A stateful redactor may
	// produce a different prefix on a second pass through the same match.
	slices.SortFunc(hits, compareHits)
	for j := start.skip; j < len(hits); j++ {
		if c.canceled() {
			return false
		}
		if len(c.items) >= maxCatalogItems {
			c.partial = true
			c.next = catalogCursor{module: module, phase: "op", at: start.at, span: span, skip: j}.String()
			return false
		}
		hit := hits[j]
		c.seen[hit.id] = hit.rank
		c.items = append(c.items, modules.Capability{ID: hit.id, Module: name, Operation: modules.Operation{
			Source: ops[hit.i].Source, Name: ops[hit.i].Name, Priority: hit.priority,
			Summary: hit.preview, Status: hit.status,
		}})
	}
	if end < len(ops) {
		c.resume(module, "op", end)
		return false
	}
	return true
}
