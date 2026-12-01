package sync

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/mmhk/xero-mirror/pkg/xero"
	"github.com/stretchr/testify/require"
)

func TestMappingInvoicePreservesDecimalString(t *testing.T) {
	synced := time.Date(2026, 5, 10, 0, 0, 0, 0, time.UTC)
	rows := []xero.Invoice{{
		InvoiceID: "inv-1", Total: json.Number("123.4500"),
		UpdatedDateUTC: xero.XeroTime{Time: synced},
	}}
	got := toStoreInvoices(rows, "t1", synced)
	require.Len(t, got, 1)
	require.Equal(t, "123.4500", got[0].Total)
	require.Equal(t, "0", got[0].AmountDue)
}

func TestMappingNullDateBecomesNil(t *testing.T) {
	date := time.Date(2026, 5, 2, 3, 4, 5, 0, time.UTC)
	rows := []xero.Invoice{
		{InvoiceID: "a"},
		{InvoiceID: "b", Date: xero.XeroTime{Time: date}},
	}
	got := toStoreInvoices(rows, "t1", time.Now().UTC())
	require.Nil(t, got[0].Date)
	require.NotNil(t, got[1].Date)
	require.True(t, got[1].Date.Equal(date))
}

// TestDecodeContactInvoiceAndLineItems 驗證 wire tag、LineItems 三種空值與 AmountPaid 保留原字串。
func TestDecodeContactInvoiceAndLineItems(t *testing.T) {
	var c xero.ContactsResponse
	require.NoError(t, json.Unmarshal([]byte(`{"Contacts":[{"ContactID":"c1","ContactStatus":"ACTIVE","AccountNumber":"A-1"}]}`), &c))
	require.Equal(t, "ACTIVE", c.Contacts[0].ContactStatus)
	require.Equal(t, "A-1", c.Contacts[0].AccountNumber)
	require.Equal(t, "ACTIVE", *toStoreContacts(c.Contacts, "t1", time.Now().UTC())[0].Status)

	var inv xero.InvoicesResponse
	require.NoError(t, json.Unmarshal([]byte(`{"Invoices":[
		{"InvoiceID":"i1","AmountPaid":12.3400},
		{"InvoiceID":"i2","LineItems":null},
		{"InvoiceID":"i3","LineItems":[]}]}`), &inv))
	rows := toStoreInvoices(inv.Invoices, "t1", time.Now().UTC())
	require.Equal(t, json.Number("12.3400"), inv.Invoices[0].AmountPaid)
	require.Equal(t, "12.3400", rows[0].AmountPaid)
	for _, r := range rows {
		require.Nil(t, r.LineItems)
	}
}

// TestDecodePaymentRefsAndDraftFilter 驗證 Payment.Invoice 三種形狀都不報錯、credit payment 取 CreditNote，
// 且 invoices／credit notes 的 DRAFT 不會寫入 mirror。
func TestDecodePaymentRefsAndDraftFilter(t *testing.T) {
	for _, raw := range []string{
		`{"Payments":[{"PaymentID":"p1","Invoice":{"InvoiceID":"i1"}}]}`,
		`{"Payments":[{"PaymentID":"p2","Invoice":[]}]}`,
		`{"Payments":[{"PaymentID":"p3","Invoice":null}]}`,
	} {
		var resp xero.PaymentsResponse
		require.NoError(t, json.Unmarshal([]byte(raw), &resp))
	}
	var cp xero.PaymentsResponse
	require.NoError(t, json.Unmarshal([]byte(`{"Payments":[{"PaymentID":"p9","CreditNote":{"CreditNoteID":"cn-9","CreditNoteNumber":"CN-9","Contact":{"ContactID":"c9"}}}]}`), &cp))
	row := toStorePayments(cp.Payments, "t1", time.Now().UTC())[0]
	require.Equal(t, "cn-9", *row.InvoiceID)
	require.Equal(t, "CN-9", *row.InvoiceNumber)
	require.Equal(t, "c9", *row.ContactID)

	now := time.Now().UTC()
	var cn xero.CreditNotesResponse
	require.NoError(t, json.Unmarshal([]byte(`{"CreditNotes":[{"CreditNoteID":"cn-1"}]}`), &cn))
	require.Nil(t, toStoreCreditNotes(cn.CreditNotes, "t1", now)[0].LineItems)
	require.Len(t, toStoreInvoices([]xero.Invoice{{InvoiceID: "d1", Status: "DRAFT"}, {InvoiceID: "a1", Status: "AUTHORISED"}}, "t1", now), 1)
	require.Len(t, toStoreCreditNotes([]xero.CreditNote{{CreditNoteID: "d2", Status: "DRAFT"}, {CreditNoteID: "a2", Status: "AUTHORISED"}}, "t1", now), 1)
}
