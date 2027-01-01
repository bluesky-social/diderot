package chunk

import (
	"strings"
	"testing"
)

// structuredMarkdownDoc returns a realistic ~7,500-rune engineering runbook with
// nested headings, fenced code blocks, Markdown tables, and prose sections.
func structuredMarkdownDoc() string {
	var sb strings.Builder
	sb.WriteString("# Diderot Operations Runbook\n\n")
	sb.WriteString("This runbook documents production failover, connection pool tuning, and incident recovery procedures for Diderot clusters running on EKS and RDS PostgreSQL.\n\n")

	sb.WriteString("## Leader Election\n\n")
	sb.WriteString("Only the active leader runs the Slack Socket Mode consumer, the Qdrant embedder worker, and the durable scope sync service. Standby replicas serve /v1/ask and /mcp traffic while polling the Postgres advisory lock.\n\n")
	sb.WriteString(strings.Repeat("The advisory lock check runs on a fixed interval and verifies the session remains bound to the pinned backend connection before extending the local lease deadline. ", 6))
	sb.WriteString("\n\n")

	sb.WriteString("### Advisory Lock Recovery\n\n")
	sb.WriteString("When a leader pod experiences a brief network stall during acquisition, check the heartbeat metrics before forcing a rollout:\n\n")
	sb.WriteString("```go\nfunc checkLease(ctx context.Context, conn *pgx.Conn) error {\n\tvar held bool\n\terr := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, lockID).Scan(&held)\n\tif err != nil || !held {\n\t\treturn fmt.Errorf(\"lease lost: %w\", err)\n\t}\n\treturn nil\n}\n```\n\n")
	sb.WriteString("Wait 10 seconds after observing a dropped lease, then verify the standby promoted cleanly before deleting the stalled pod.\n\n")

	sb.WriteString("## Qdrant Shard Topology\n\n")
	sb.WriteString("The production collection uses five logical shards with two cross-AZ replicas per shard and scalar int8 quantization kept in RAM.\n\n")
	sb.WriteString("| Parameter | Production Value | Notes |\n")
	sb.WriteString("| --- | --- | --- |\n")
	for i := 0; i < 18; i++ {
		sb.WriteString("| `shard_setting_")
		sb.WriteByte(byte('a' + i%26))
		sb.WriteString("` | `enabled` | Verified across all five shards during rolling upgrades and snapshot restores |\n")
	}
	sb.WriteString("\n")

	sb.WriteString("## Database Incident Procedures\n\n")
	sb.WriteString(strings.Repeat("During high-throughput backfills, batch writers lock the parent events row in ascending primary-key order before modifying child chunk, image, or document rows so concurrent workers never trigger circular waits. ", 8))
	sb.WriteString("\n\n")

	sb.WriteString("### Deadlock Triage\n\n")
	sb.WriteString("If Postgres reports SQLSTATE 40P01 in the embedder or document backfill logs, inspect the lock graph with:\n\n")
	sb.WriteString("```sql\nSELECT pid, relation::regclass, mode, granted, query\n  FROM pg_locks l\n  JOIN pg_stat_activity a USING (pid)\n WHERE NOT granted\n ORDER BY query_start;\n```\n\n")
	sb.WriteString("Cancel only the backfill query, never the live ingest transaction.\n")
	return sb.String()
}

type chunkQualityReport struct {
	TotalChunks     int
	SplitCodeFences int
	OrphanTableRows int
	MaxChunkRunes   int
	AvgChunkRunes   int
}

func measureChunkQuality(chunks []string) chunkQualityReport {
	rep := chunkQualityReport{TotalChunks: len(chunks)}
	totalRunes := 0
	for _, c := range chunks {
		n := RuneCount(c)
		totalRunes += n
		if n > rep.MaxChunkRunes {
			rep.MaxChunkRunes = n
		}
		// Count ``` fence lines in chunk; an odd count means a fenced block was split mid-block.
		fenceLines := 0
		hasTableRow := false
		hasTableSep := false
		for _, line := range strings.Split(c, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
				fenceLines++
			}
			if strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|") {
				if strings.Contains(trimmed, "---") {
					hasTableSep = true
				} else {
					hasTableRow = true
				}
			}
		}
		if fenceLines%2 != 0 {
			rep.SplitCodeFences++
		}
		if hasTableRow && !hasTableSep {
			rep.OrphanTableRows++
		}
	}
	if len(chunks) > 0 {
		rep.AvgChunkRunes = totalRunes / len(chunks)
	}
	return rep
}

func TestChunkQualityMetrics(t *testing.T) {
	doc := structuredMarkdownDoc()
	pieces := Split(doc)
	chunks := make([]string, len(pieces))
	for i, p := range pieces {
		chunks[i] = p.Content
	}
	rep := measureChunkQuality(chunks)
	t.Logf("CHUNK QUALITY REPORT: doc_runes=%d chunks=%d avg_runes=%d max_runes=%d split_code_fences=%d orphan_table_chunks=%d",
		RuneCount(doc), rep.TotalChunks, rep.AvgChunkRunes, rep.MaxChunkRunes, rep.SplitCodeFences, rep.OrphanTableRows)
	if rep.SplitCodeFences != 0 {
		t.Fatalf("SplitCodeFences = %d, want 0", rep.SplitCodeFences)
	}
	if rep.OrphanTableRows != 0 {
		t.Fatalf("OrphanTableRows = %d, want 0", rep.OrphanTableRows)
	}
	var foundAdvisory, foundDeadlock bool
	for _, p := range pieces {
		if strings.Contains(p.Content, "checkLease") &&
			p.HeadingPath == "Diderot Operations Runbook > Leader Election > Advisory Lock Recovery" {
			foundAdvisory = true
		}
		if strings.Contains(p.Content, "SQLSTATE 40P01") &&
			p.HeadingPath == "Diderot Operations Runbook > Database Incident Procedures > Deadlock Triage" {
			foundDeadlock = true
		}
	}
	if !foundAdvisory {
		t.Fatal("missing expected heading breadcrumb for Advisory Lock Recovery chunk")
	}
	if !foundDeadlock {
		t.Fatal("missing expected heading breadcrumb for Deadlock Triage chunk")
	}
}

func TestSplitOversizedFenceAndTableStayWellFormed(t *testing.T) {
	var code strings.Builder
	code.WriteString("# Big Code\n\n```go\n")
	for i := 0; i < 120; i++ {
		code.WriteString("\tfmt.Println(\"line of go code that makes this block exceed maxBlockRunes\")\n")
	}
	code.WriteString("```\n")
	codePieces := Split(code.String())
	if len(codePieces) < 2 {
		t.Fatalf("oversized code block produced %d pieces, want >= 2", len(codePieces))
	}
	var codeChunks []string
	for _, p := range codePieces {
		codeChunks = append(codeChunks, p.Content)
		if p.HeadingPath != "Big Code" {
			t.Fatalf("unexpected heading path %q", p.HeadingPath)
		}
	}
	if rep := measureChunkQuality(codeChunks); rep.SplitCodeFences != 0 {
		t.Fatalf("oversized fence had SplitCodeFences=%d", rep.SplitCodeFences)
	}

	var tbl strings.Builder
	tbl.WriteString("# Big Table\n\n| ColA | ColB |\n| --- | --- |\n")
	for i := 0; i < 80; i++ {
		tbl.WriteString("| key_value_entry_long | description_text_padding_for_row |\n")
	}
	tblPieces := Split(tbl.String())
	if len(tblPieces) < 2 {
		t.Fatalf("oversized table produced %d pieces, want >= 2", len(tblPieces))
	}
	var tblChunks []string
	for _, p := range tblPieces {
		tblChunks = append(tblChunks, p.Content)
		if !strings.Contains(p.Content, "| ColA | ColB |") {
			t.Fatalf("table continuation chunk missing repeated header: %q", p.Content[:min(80, len(p.Content))])
		}
	}
	if rep := measureChunkQuality(tblChunks); rep.OrphanTableRows != 0 {
		t.Fatalf("oversized table had OrphanTableRows=%d", rep.OrphanTableRows)
	}
}

func TestSplitPathologicalBoundsAndATXHeadings(t *testing.T) {
	// 1. CommonMark ATX headings: trailing '#' without leading space is preserved (C#, F#).
	csDoc := "# C#\n\n## F# Guide\n\n" + strings.Repeat("Functional and object-oriented code examples in C# and F#. ", 40)
	csPieces := Split(csDoc)
	foundCS := false
	for _, p := range csPieces {
		if p.HeadingPath == "C# > F# Guide" {
			foundCS = true
		}
	}
	if !foundCS {
		t.Fatalf("C#/F# heading breadcrumb corrupted: got %+v", csPieces)
	}

	// 2. Oversized heading breadcrumb is bounded to maxHeadingBreadcrumbRunes per level.
	longHead := "# " + strings.Repeat("H", 5000) + "\n\n## Sub\n\n" + strings.Repeat("body ", 400)
	headPieces := Split(longHead)
	for i, p := range headPieces {
		if RuneCount(p.HeadingPath) > maxHeadingBreadcrumbRunes+20 {
			t.Fatalf("piece %d HeadingPath unbounded (%d runes)", i, RuneCount(p.HeadingPath))
		}
		if RuneCount(p.Content) > maxBlockRunes {
			t.Fatalf("piece %d Content exceeded maxBlockRunes (%d runes)", i, RuneCount(p.Content))
		}
	}

	// 3. Single-line minified JSON inside code fence is bounded.
	jsonFence := "```json\n" + strings.Repeat(`{"key":"value"},`, 300) + "\n```\n"
	jfPieces := Split(jsonFence)
	if len(jfPieces) < 3 {
		t.Fatalf("single-line JSON fence produced %d pieces, want >= 3", len(jfPieces))
	}
	for i, p := range jfPieces {
		if RuneCount(p.Content) > maxBlockRunes {
			t.Fatalf("json fence piece %d exceeded maxBlockRunes (%d runes)", i, RuneCount(p.Content))
		}
	}

	// 4. Oversized wide table header and oversized single row stay bounded without amplification.
	wideHeader := "|" + strings.Repeat(" col |", 250) + "\n|" + strings.Repeat(" --- |", 250) + "\n"
	wideTable := wideHeader + strings.Repeat("| a | b |\n", 40)
	wtPieces := Split(wideTable)
	totalOut := 0
	for i, p := range wtPieces {
		n := RuneCount(p.Content)
		totalOut += n
		if n > maxBlockRunes {
			t.Fatalf("wide table piece %d exceeded maxBlockRunes (%d runes)", i, n)
		}
	}
	if totalOut > len(wideTable)*3 {
		t.Fatalf("wide table amplified output: in=%d out=%d", len(wideTable), totalOut)
	}

	bigRowTable := "| A |\n| --- |\n| " + strings.Repeat("z", 3500) + " |\n"
	brPieces := Split(bigRowTable)
	if len(brPieces) < 3 {
		t.Fatalf("oversized table row produced %d pieces, want >= 3", len(brPieces))
	}
	for i, p := range brPieces {
		if RuneCount(p.Content) > maxBlockRunes {
			t.Fatalf("big row table piece %d exceeded maxBlockRunes (%d runes)", i, RuneCount(p.Content))
		}
	}
}
