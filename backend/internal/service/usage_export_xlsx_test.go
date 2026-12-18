package service

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func usageWorkbookSheet(t *testing.T, data []byte) []byte {
	t.Helper()
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	require.Len(t, archive.File, 5)
	var worksheet []byte
	for _, entry := range archive.File {
		r, err := entry.Open()
		require.NoError(t, err)
		body, err := io.ReadAll(r)
		require.NoError(t, err)
		require.NoError(t, r.Close())
		decoder := xml.NewDecoder(bytes.NewReader(body))
		for {
			_, err = decoder.Token()
			if err == io.EOF {
				break
			}
			require.NoError(t, err, entry.Name)
		}
		if entry.Name == "xl/worksheets/sheet1.xml" {
			worksheet = body
		}
	}
	require.NotEmpty(t, worksheet)
	return worksheet
}

func TestUsageExportXLSXStreamsLiteralCells(t *testing.T) {
	for _, language := range []string{"en", "zh"} {
		var output bytes.Buffer
		writer, err := newUsageXLSX(&output, language)
		require.NoError(t, err)
		row := make([]any, usageExportColumnCount)
		row[0] = "=HYPERLINK(\"https://example.invalid\")"
		row[1] = "<&>中文\r\n\x00_x000A_"
		row[2] = int64(123)
		row[3] = 4.5
		row[usageExportColumnCount-1] = "last"
		require.NoError(t, writer.WriteRow(row))
		require.NoError(t, writer.Close())
		require.NoError(t, writer.Close())
		sheet := string(usageWorkbookSheet(t, output.Bytes()))
		require.Contains(t, sheet, `<c r="A2" t="inlineStr"><is><t xml:space="preserve">=HYPERLINK(`)
		require.Contains(t, sheet, `&lt;&amp;&gt;中文_x000D_`)
		require.Contains(t, sheet, `_x0000__x005F_x000A_`)
		require.Contains(t, sheet, `<c r="C2"><v>123</v></c>`)
		require.Contains(t, sheet, `<c r="D2"><v>4.5</v></c>`)
		require.Contains(t, sheet, `<c r="BN2" t="inlineStr">`)
		require.Contains(t, sheet, `<autoFilter ref="A1:BN2"/>`)
		require.NotContains(t, sheet, `<f>`)
		require.Error(t, writer.WriteRow(row))
	}
}

type usageExportBrokenWriter struct{}

func (usageExportBrokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestUsageExportXLSXLimitsAndErrors(t *testing.T) {
	writer, err := newUsageXLSX(io.Discard, "en")
	require.NoError(t, err)
	require.Error(t, writer.WriteRow([]any{"short"}))
	row := make([]any, usageExportColumnCount)
	row[0] = strings.Repeat("😀", 16384)
	require.ErrorContains(t, writer.WriteRow(row), "text limit")
	require.Error(t, writer.Close())
	writer, err = newUsageXLSX(usageExportBrokenWriter{}, "en")
	if err == nil {
		err = writer.Close()
	}
	require.True(t, errors.Is(err, io.ErrClosedPipe), "%v", err)
}

func TestUsageExportRowPreservesColumnsAndBilling(t *testing.T) {
	requested, actual, upstream, responseModel, inbound := "max", "xhigh", "mapped", "actual-model", "/v1/responses"
	mismatch, accountRate, accountStats, firstToken := true, 0.0, 2.0, 1234
	log := &UsageLog{
		CreatedAt: time.Date(2026, 11, 16, 1, 2, 3, 400, time.UTC),
		User:      &User{Email: "user@example.invalid", Username: "  Alice \t"}, APIKey: &APIKey{Name: "key"}, Account: &Account{Name: "account"}, Group: &Group{Name: "group"},
		Model: "stored", RequestedModel: "public", UpstreamModel: &upstream, UpstreamResponseModel: &responseModel, UpstreamModelMismatch: &mismatch,
		RequestedReasoningEffort: &requested, ReasoningEffort: &actual, InboundEndpoint: &inbound, RequestType: RequestTypeStream,
		InputTokens: 1, OutputTokens: 2, CacheReadTokens: 3, CacheCreationTokens: 4,
		InputCost: 0.0000012, OutputCost: 0.0000023, CacheReadCost: 0.0000034, CacheCreationCost: 0.0000045,
		TotalCost: 1, ActualCost: 0.7, AccountStatsCost: &accountStats, AccountRateMultiplier: &accountRate, FirstTokenMs: &firstToken,
		GrokSafetyRejection: &GrokSafetyRejection{Fee: 0.2, UpstreamClientRequestID: "up-client"},
	}
	row := usageExportRow(log, UsageExportSpec{Language: "en", Timezone: "Asia/Tokyo"})
	require.Len(t, row, usageExportColumnCount)
	require.Len(t, row, 66)
	require.Equal(t, "Username", usageExportHeaders("en")[2])
	require.Equal(t, "用户名", usageExportHeaders("zh")[2])
	require.Equal(t, "2026-11-16T01:02:03.0000004Z", row[0])
	require.Equal(t, []any{"user@example.invalid", "Alice", "key", "account"}, row[1:5])
	require.Equal(t, []any{"public", "mapped", "actual-model", "Yes", "Max", "XHigh", "group"}, row[5:12])
	require.Equal(t, []any{1, 2, 3, 4}, row[15:19])
	require.Equal(t, []any{0.0000012, 0.0000023, 0.0, 0.0, 0.0000034, 0.0000045}, row[19:25])
	require.Equal(t, []any{"0.000", "0.000", "1.000000", "0.700000", "0.200000"}, row[25:30])
	require.Equal(t, firstToken, row[30])
	require.Equal(t, "", row[31])
	require.Equal(t, []any{"0.50000000", "0.20000000", "up-client"}, row[37:40])
	log.GrokSafetyRejection = nil
	log.AccountStatsCost = nil
	log.AccountRateMultiplier = nil
	log.RequestedReasoningEffort = nil
	log.ReasoningEffort = nil
	log.User.Username = " \t "
	row = usageExportRow(log, UsageExportSpec{Language: "zh"})
	require.Equal(t, "", row[2])
	require.Equal(t, "是", row[8])
	require.Equal(t, "-", row[9])
	require.Equal(t, "-", row[10])
	require.Equal(t, "流式", row[14])
	require.Equal(t, "1.000000", row[29])
	for _, cell := range row[36:] {
		require.Equal(t, "", cell)
	}
}

func TestUsageExportDelegatedSearch(t *testing.T) {
	detail := &WebToolDelegation{ParentID: "p", Round: 2, Operation: "search", TargetGroupID: 16, TargetGroup: "target", Provider: "openai", Mode: "hosted", Calls: 1, UnitPrice: 0.02, ToolCost: 0.01, TokenCost: 0.03}
	row := usageExportRow(&UsageLog{WebToolDelegation: detail}, UsageExportSpec{Language: "zh"})
	require.Equal(t, "目标分组", usageExportHeaders("zh")[48])
	require.Equal(t, "Web failure", usageExportHeaders("en")[55])
	require.Equal(t, []interface{}{"p", "2", "search", "16", "target", "openai", "hosted", "1", "0.02000000", "0.01000000", "0.03000000", ""}, row[44:56])
	require.Equal(t, "AZ", usageExportColumn(51))
	require.Equal(t, "BA", usageExportColumn(52))
}

func TestUsageExportMultimodal(t *testing.T) {
	detail := &MediaUsageDetail{TaskID: "mt_123", Kind: "video", Status: "succeeded", Seconds: 5, Quantity: 6, Unit: "per_second", Resolution: "720p", Tier: "720p", Version: "v3"}
	row := usageExportRow(&UsageLog{MediaDetail: detail}, UsageExportSpec{})
	require.Equal(t, "价格版本", usageExportHeaders("zh")[65])
	require.Equal(t, []interface{}{"mt_123", "video", "succeeded", "720p", 5.0, int64(0), "per_second", "720p", 6.0, "v3"}, row[56:])
}

func TestUsageExportDeepSeekToolDetails(t *testing.T) {
	for _, operation := range []string{"search", "fetch"} {
		log := &UsageLog{TotalCost: 0.005, ActualCost: 0.0025,
			DeepSeekToolUsage: &DeepSeekToolUsage{CallID: "private-call", Operation: operation, Count: 1, PricePer1K: 5, RateMultiplier: 0.5}}
		row := usageExportRow(log, UsageExportSpec{Language: "en"})
		require.Equal(t, operation, row[40])
		require.Equal(t, "1", row[41])
		require.Equal(t, "5.00000000", row[42])
		require.Equal(t, "0.50000000", row[43])
		require.Equal(t, "0.002500", row[28])
		require.NotContains(t, row, "private-call")
		log.DeepSeekToolUsage.PricePer1K = 0
		log.DeepSeekToolUsage.RateMultiplier = 0
		row = usageExportRow(log, UsageExportSpec{Language: "zh"})
		require.Equal(t, "0.00000000", row[42])
		require.Equal(t, "0.00000000", row[43])
	}
}

func TestUsageExportNumericCostComponents(t *testing.T) {
	logs := []*UsageLog{
		{InputCost: 0.001, ImageInputCost: 0.020, ImageOutputCost: 0.120, TotalCost: 0.141},
		{OutputCost: 0.003, CacheReadCost: 0.002, CacheCreationCost: 0.004, TotalCost: 0.009},
	}
	for _, language := range []string{"en", "zh"} {
		var output bytes.Buffer
		writer, err := newUsageXLSX(&output, language)
		require.NoError(t, err)
		for _, log := range logs {
			require.NoError(t, writer.WriteRow(usageExportRow(log, UsageExportSpec{Language: language})))
		}
		require.NoError(t, writer.Close())
		var sheet struct {
			Rows []struct {
				Cells []struct {
					Reference string `xml:"r,attr"`
					Type      string `xml:"t,attr"`
					Value     string `xml:"v"`
				} `xml:"c"`
			} `xml:"sheetData>row"`
		}
		require.NoError(t, xml.Unmarshal(usageWorkbookSheet(t, output.Bytes()), &sheet))
		require.Len(t, sheet.Rows, 3)
		want := [][]string{{"0.001", "0", "0.02", "0.12", "0", "0"}, {"0", "0.003", "0", "0", "0.002", "0.004"}}
		for i, costs := range want {
			for j, cost := range costs {
				cell := sheet.Rows[i+1].Cells[j+19]
				require.Empty(t, cell.Type, cell.Reference)
				require.Equal(t, cost, cell.Value, cell.Reference)
			}
		}
	}
}

func TestUsageExportPrecisionMatchesBrowser(t *testing.T) {
	for _, tt := range []struct {
		input float64
		want  string
	}{{0, "0.000"}, {1, "1.000"}, {0.1, "0.1000"}, {0.001, "0.001000"}, {10000, "1.000e+4"}, {1e-7, "1.000e-7"}, {1e-6, "0.000001000"}, {9999.5, "1.000e+4"}, {-2.5, "-2.500"}} {
		require.Equal(t, tt.want, usageExportPrecision(tt.input))
	}
	for value, want := range map[string]string{"none": "-", "minimal": "-", "extra-high": "XHigh", "x_high": "XHigh", " maximum ": "maximum"} {
		require.Equal(t, want, usageExportEffort(value))
	}
}

func BenchmarkUsageExportXLSX(b *testing.B) {
	row := usageExportRow(&UsageLog{Model: "model", RequestID: "request", InputTokens: 1200, OutputTokens: 50, CreatedAt: time.Unix(0, 0)}, UsageExportSpec{Language: "en"})
	b.ReportAllocs()
	for n := 0; n < b.N; n++ {
		writer, err := newUsageXLSX(io.Discard, "en")
		if err != nil {
			b.Fatal(err)
		}
		for i := 0; i < 1000; i++ {
			if err = writer.WriteRow(row); err != nil {
				b.Fatal(err)
			}
		}
		if err = writer.Close(); err != nil {
			b.Fatal(err)
		}
	}
}
