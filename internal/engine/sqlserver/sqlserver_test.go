package sqlserver

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/marcosfons/dbmap/internal/engine"
)

func TestTypeText(t *testing.T) {
	for want, got := range map[string]string{
		"nvarchar(40)":  typeText("nvarchar", 80, 0, 0),
		"varchar(max)":  typeText("varchar", -1, 0, 0),
		"decimal(12,2)": typeText("decimal", 9, 12, 2),
		"datetime2(3)":  typeText("datetime2", 8, 23, 3),
		"datetime2":     typeText("datetime2", 8, 27, 7),
		"int":           typeText("int", 4, 10, 0),
	} {
		if got != want {
			t.Errorf("want %s, got %s", want, got)
		}
	}
}

func TestDisplay(t *testing.T) {
	day := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)
	at := time.Date(2026, 10, 28, 7, 7, 28, 423000000, time.UTC)
	cases := []struct {
		v    any
		typ  string
		want any
	}{
		{[]byte("12.50"), "DECIMAL", json.Number("12.50")},
		{day, "DATETIME", "2026-10-28"},
		{at, "DATETIME", "2026-10-28 07:07:28.423"},
		{at, "DATE", "2026-10-28"},
		{[]byte{0xde, 0xad}, "VARBINARY", "0xDEAD"},
		{int64(7), "INT", json.Number("7")},
		{"Ana Co", "NVARCHAR", "Ana Co"},
	}
	for _, c := range cases {
		if got := display(c.v, c.typ, 80); got != c.want {
			t.Errorf("%v as %s: want %v, got %v", c.v, c.typ, c.want, got)
		}
	}
	if got := display(strings.Repeat("x", 100), "NVARCHAR", 10); got != "xxxxxxxxxx …[100 bytes]" {
		t.Errorf("cut: %v", got)
	}
}

const samplePlan = `<ShowPlanXML xmlns="http://schemas.microsoft.com/sqlserver/2004/07/showplan"><BatchSequence><Batch><Statements>
<StmtSimple StatementType="SELECT" StatementSubTreeCost="12.5" StatementEstRows="10">
 <QueryPlan DegreeOfParallelism="4">
  <MissingIndexes><MissingIndexGroup Impact="80.5"><MissingIndex Database="[shop]" Schema="[sales]" Table="[invoice]">
   <ColumnGroup Usage="EQUALITY"><Column Name="[customer_id]"/></ColumnGroup>
   <ColumnGroup Usage="INCLUDE"><Column Name="[status]"/></ColumnGroup>
  </MissingIndex></MissingIndexGroup></MissingIndexes>
  <QueryTimeStats CpuTime="40" ElapsedTime="25"/>
  <RelOp PhysicalOp="Hash Match" LogicalOp="Inner Join" EstimateRows="10" EstimatedTotalSubtreeCost="12.5">
   <RunTimeInformation><RunTimeCountersPerThread Thread="0" ActualRows="5000" ActualExecutions="1" ActualElapsedms="25"/></RunTimeInformation>
   <Hash>
    <RelOp PhysicalOp="Clustered Index Scan" LogicalOp="Clustered Index Scan" EstimateRows="1000" EstimatedTotalSubtreeCost="10">
     <RunTimeInformation><RunTimeCountersPerThread Thread="0" ActualRows="1000" ActualExecutions="1" ActualElapsedms="20"/></RunTimeInformation>
     <IndexScan><Object Database="[shop]" Schema="[sales]" Table="[invoice]" Index="[pk_invoice]"/></IndexScan>
    </RelOp>
    <RelOp PhysicalOp="Index Seek" LogicalOp="Index Seek" EstimateRows="1" EstimatedTotalSubtreeCost="0.5">
     <IndexScan><Object Schema="[crm]" Table="[customer]" Index="[pk_customer]"/></IndexScan>
    </RelOp>
   </Hash>
  </RelOp>
 </QueryPlan>
</StmtSimple></Statements></Batch></BatchSequence></ShowPlanXML>`

func TestReadPlan(t *testing.T) {
	lines, err := readPlan(samplePlan, true, false)
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Join(lines, "\n")
	for _, want := range []string{
		"statement 1: select, estimated cost 12.50, 10 rows, parallel DOP 4; ran 25 ms (cpu 40 ms)",
		"-> Hash Match (Inner Join)  est 10 rows, cost 2  actual 5.0k rows, 25 ms  [estimate off 500x under]",
		"  -> Clustered Index Scan on sales.invoice using pk_invoice  est 1.0k rows, cost 10  actual 1.0k rows, 20 ms",
		"  -> Index Seek on crm.customer using pk_customer",
		"missing index (the server's estimate: 80% less cost): CREATE INDEX ... ON [sales].[invoice] ([customer_id]) INCLUDE ([status])",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q in:\n%s", want, text)
		}
	}
	sum, _ := readPlan(samplePlan, true, true)
	if s := strings.Join(sum, "\n"); !strings.Contains(s, "hot: Clustered Index Scan") || !strings.Contains(s, "misestimate: Hash Match") {
		t.Errorf("summary:\n%s", s)
	}
}

func TestBatchStaysWhole(t *testing.T) {
	for text, want := range map[string]engine.StmtKind{
		"SET NOCOUNT ON; DECLARE @t TABLE (id int); INSERT INTO @t VALUES (1); SELECT * FROM @t": engine.Read,
		"SELECT 1; SELECT 2": engine.Read,
		"SELECT * INTO #x FROM sales.invoice; DELETE FROM #x; SELECT * FROM #x": engine.Read,
		"UPDATE sales.invoice SET status = 'void' WHERE id = 1":                 engine.Write,
		"DECLARE @n int = 1; DROP TABLE sales.note":                             engine.DDL,
	} {
		sts, _ := parse(text)
		if len(sts) != 1 || sts[0].Kind != want || sts[0].SQL != text {
			t.Errorf("%q: %+v", text, sts)
		}
	}
}
