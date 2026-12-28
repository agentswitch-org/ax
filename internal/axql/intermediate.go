package axql

import sql "modernc.org/sqlite/lib"

// checkIntermediates runs only on the statement's own SQLite thread, between
// VM instructions. SQLite's public memory counter is process-wide, and neither
// DBSTATUS_CACHE_USED nor STMTSTATUS_MEMUSED counts transient sort records and
// ephemeral B-trees. Use the pinned modernc binding's generated VDBE types,
// not copied offsets. Keep the native materialization tests when upgrading it.
//
// This is a sampled payload budget, not a heap/RSS limit: it excludes fixed
// cursor setup (schema/root pages), allocator overhead and temporary scalar
// scratch. SQLite separately caps single values/records and VM complexity.
// Only this leased statement can own these cursors; no global limits change.
func (c *connection) checkIntermediates() error {
	vm := native[sql.TVdbe](c.stmt)
	if vm.FapCsr == 0 {
		return nil
	}
	var used int64
	for _, addr := range nativeSlice[uintptr](vm.FapCsr, vm.FnCursor) {
		if addr == 0 {
			continue
		}
		cur := native[sql.TVdbeCursor](addr)
		// Fuc is SQLite's tagged union. FpCursor occupies the same field
		// as FpSorter. Never dereference a virtual/pseudo cursor as either.
		p := cur.Fuc.FpCursor
		if p == 0 {
			continue
		}
		switch cur.FeCurType {
		case sql.CURTYPE_SORTER:
			s := native[sql.TVdbeSorter](p)
			used += s.Flist.FszPMA
		case sql.CURTYPE_BTREE:
			bt := native[sql.TBtCursor](p).FpBt
			if bt == 0 {
				continue
			}
			tree := native[sql.TBtShared](bt)
			if tree.FnPage > 2 {
				used += int64(tree.FnPage-2) * int64(tree.FpageSize)
			}
		}
	}
	return c.budget.checkMemory(used)
}
