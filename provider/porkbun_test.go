/*
Copyright 2022 The Kubernetes Authors.
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package porkbun

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	pb "github.com/nrdcg/porkbun"

	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/external-dns/endpoint"
	"sigs.k8s.io/external-dns/plan"
)

func TestPorkbunProvider(t *testing.T) {
	t.Run("EndpointZoneName", testEndpointZoneName)
	t.Run("GetIDforRecord", testGetIDforRecord)
	t.Run("ConvertToPorkbunRecord", testConvertToPorkbunRecord)
	t.Run("ResolveRecordIDs", testResolveRecordIDs)
	t.Run("NewPorkbunProvider", testNewPorkbunProvider)
	t.Run("ApplyChanges", testApplyChanges)
	t.Run("ApplyChangesRetrieveRecordsError", testApplyChangesRetrieveRecordsError)
	t.Run("Records", testRecords)
}

func testEndpointZoneName(t *testing.T) {
	zoneList := []string{"bar.org", "baz.org"}

	// in zone list
	ep1 := endpoint.Endpoint{
		DNSName:    "foo.bar.org",
		Targets:    endpoint.Targets{"5.5.5.5"},
		RecordType: endpoint.RecordTypeA,
	}

	// not in zone list
	ep2 := endpoint.Endpoint{
		DNSName:    "foo.foo.org",
		Targets:    endpoint.Targets{"5.5.5.5"},
		RecordType: endpoint.RecordTypeA,
	}

	// matches zone exactly
	ep3 := endpoint.Endpoint{
		DNSName:    "baz.org",
		Targets:    endpoint.Targets{"5.5.5.5"},
		RecordType: endpoint.RecordTypeA,
	}

	assert.Equal(t, endpointZoneName(&ep1, zoneList), "bar.org")
	assert.Equal(t, endpointZoneName(&ep2, zoneList), "")
	assert.Equal(t, endpointZoneName(&ep3, zoneList), "baz.org")
}

func testGetIDforRecord(t *testing.T) {
	zoneName := "example.com"
	heritage := "heritage=external-dns,external-dns/owner=default,external-dns/resource=service/default/nginx"

	// Records as returned by Porkbun's DNS Retrieve: fully qualified names.
	// The apex may come back as the zone FQDN or as "@".
	ncRecordList := []pb.Record{
		{
			Name:    "foo.example.com",
			Type:    "TXT",
			Content: heritage,
			ID:      "10",
		},
		{
			Name:    "example.com",
			Type:    "A",
			Content: "5.5.5.5",
			ID:      "11",
		},
		{
			Name:    "@",
			Type:    "AAAA",
			Content: "2001:db8::1",
			ID:      "12",
		},
		{
			Name:    "www.example.com",
			Type:    "A",
			Content: "5.5.5.5",
			ID:      "13",
		},
	}

	// subdomain record matches by FQDN
	ep := endpoint.Endpoint{
		DNSName:    "foo.example.com",
		RecordType: endpoint.RecordTypeTXT,
		Targets:    endpoint.Targets{heritage},
	}
	assert.Equal(t, "10", getIDforRecord(&ep, heritage, zoneName, &ncRecordList))

	// a quoted TXT target, as serialized by external-dns' TXT registry, still matches
	ep = endpoint.Endpoint{
		DNSName:    "foo.example.com",
		RecordType: endpoint.RecordTypeTXT,
		Targets:    endpoint.Targets{"\"" + heritage + "\""},
	}
	assert.Equal(t, "10", getIDforRecord(&ep, "\""+heritage+"\"", zoneName, &ncRecordList))

	// apex record matches when Porkbun returns the zone FQDN
	ep = endpoint.Endpoint{
		DNSName:    "example.com",
		RecordType: endpoint.RecordTypeA,
		Targets:    endpoint.Targets{"5.5.5.5"},
	}
	assert.Equal(t, "11", getIDforRecord(&ep, "5.5.5.5", zoneName, &ncRecordList))

	// apex record matches when Porkbun returns "@"
	ep = endpoint.Endpoint{
		DNSName:    "example.com",
		RecordType: endpoint.RecordTypeAAAA,
		Targets:    endpoint.Targets{"2001:db8::1"},
	}
	assert.Equal(t, "12", getIDforRecord(&ep, "2001:db8::1", zoneName, &ncRecordList))

	// no match on differing content
	ep = endpoint.Endpoint{
		DNSName:    "foo.example.com",
		RecordType: endpoint.RecordTypeTXT,
		Targets:    endpoint.Targets{"other"},
	}
	assert.Equal(t, "", getIDforRecord(&ep, "other", zoneName, &ncRecordList))

	// no match on differing name
	ep = endpoint.Endpoint{
		DNSName:    "bar.example.com",
		RecordType: endpoint.RecordTypeTXT,
		Targets:    endpoint.Targets{heritage},
	}
	assert.Equal(t, "", getIDforRecord(&ep, heritage, zoneName, &ncRecordList))
}

func testConvertToPorkbunRecord(t *testing.T) {
	zoneName := "bar.org"
	heritage := "heritage=external-dns,external-dns/owner=default,external-dns/resource=service/default/nginx"

	// in zone list
	ep1 := endpoint.Endpoint{
		DNSName:    "foo.bar.org",
		Targets:    endpoint.Targets{"5.5.5.5"},
		RecordType: endpoint.RecordTypeA,
	}

	// not in zone list
	ep2 := endpoint.Endpoint{
		DNSName:    "foo.foo.org",
		Targets:    endpoint.Targets{"5.5.5.5"},
		RecordType: endpoint.RecordTypeA,
	}

	// matches zone exactly (apex)
	ep3 := endpoint.Endpoint{
		DNSName:    "bar.org",
		Targets:    endpoint.Targets{"5.5.5.5"},
		RecordType: endpoint.RecordTypeA,
	}

	// TXT with a quoted target, as serialized by external-dns' TXT registry
	ep4 := endpoint.Endpoint{
		DNSName:    "foo.baz.org",
		Targets:    endpoint.Targets{"\"" + heritage + "\""},
		RecordType: endpoint.RecordTypeTXT,
	}

	epList := []*endpoint.Endpoint{&ep1, &ep2, &ep3, &ep4}

	// Existing records as returned by Porkbun's DNS Retrieve: fully qualified names.
	existingRecords := []pb.Record{
		{
			ID:      "10",
			Name:    "foo.bar.org",
			Type:    "A",
			Content: "5.5.5.5",
		},
		{
			ID:      "15",
			Name:    "foo.foo.org",
			Type:    "A",
			Content: "5.5.5.5",
		},
		{
			ID:      "16",
			Name:    "bar.org",
			Type:    "A",
			Content: "5.5.5.5",
		},
		{
			ID:      "17",
			Name:    "foo.baz.org",
			Type:    "TXT",
			Content: heritage,
		},
	}

	// Expected records sent to Porkbun: names relative to the zone, TXT quotes
	// stripped, and IDs resolved from the existing records.
	expected := []pb.Record{
		{
			ID:      "10",
			Name:    "foo",
			Type:    "A",
			Content: "5.5.5.5",
		},
		{
			ID:      "15",
			Name:    "foo.foo.org",
			Type:    "A",
			Content: "5.5.5.5",
		},
		{
			ID:      "16",
			Name:    "@",
			Type:    "A",
			Content: "5.5.5.5",
		},
		{
			ID:      "17",
			Name:    "foo.baz.org",
			Type:    "TXT",
			Content: heritage,
		},
	}

	assert.Equal(t, &expected, convertToPorkbunRecord(&existingRecords, epList, zoneName, false))
}

// testResolveRecordIDs is a regression test for update/delete record ID
// resolution. Porkbun's DNS Retrieve returns fully qualified record names
// while create sends zone-relative names; update/delete must resolve IDs
// from the retrieved records. Previously the zone-relative name was matched
// against the fully qualified name, no record ID was resolved, and parsing
// the empty ID failed with "unable to parse record ID".
func testResolveRecordIDs(t *testing.T) {
	zoneName := "bar.org"
	heritage := "heritage=external-dns,external-dns/owner=default,external-dns/resource=service/default/nginx"

	// Records as returned by Porkbun's DNS Retrieve: fully qualified names.
	// The apex may come back as the zone FQDN or as "@".
	recs := []pb.Record{
		{ID: "101", Name: "foo.bar.org", Type: "A", Content: "5.5.5.5"},
		{ID: "102", Name: "bar.org", Type: "A", Content: "1.2.3.4"},
		{ID: "103", Name: "@", Type: "A", Content: "9.9.9.9"},
		{ID: "104", Name: "bar.org", Type: "TXT", Content: heritage},
		{ID: "105", Name: "txt.bar.org", Type: "TXT", Content: "\"" + heritage + "\""},
	}

	// Endpoints of records that already exist, as queued for update or delete.
	endpoints := []*endpoint.Endpoint{
		{DNSName: "foo.bar.org", Targets: endpoint.Targets{"5.5.5.5"}, RecordType: endpoint.RecordTypeA},
		{DNSName: "bar.org", Targets: endpoint.Targets{"1.2.3.4"}, RecordType: endpoint.RecordTypeA},
		{DNSName: "bar.org", Targets: endpoint.Targets{"9.9.9.9"}, RecordType: endpoint.RecordTypeA},
		{DNSName: "bar.org", Targets: endpoint.Targets{heritage}, RecordType: endpoint.RecordTypeTXT},
		{DNSName: "txt.bar.org", Targets: endpoint.Targets{"\"" + heritage + "\""}, RecordType: endpoint.RecordTypeTXT},
	}

	records := convertToPorkbunRecord(&recs, endpoints, zoneName, true)
	if assert.Len(t, *records, len(endpoints)) {
		for i, rec := range *records {
			id, err := strconv.Atoi(rec.ID)
			assert.NoError(t, err, "record %d: ID %q is not a numeric Porkbun record ID", i, rec.ID)
			assert.Equal(t, 101+i, id, "record %d resolved to the wrong ID", i)
		}
	}
}

func testNewPorkbunProvider(t *testing.T) {
	domainFilter := []string{"example.com"}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	p, err := NewPorkbunProvider(&domainFilter, "KEY", "PASSWORD", true, logger)
	assert.NotNil(t, p.client)
	assert.NoError(t, err)

	_, err = NewPorkbunProvider(&domainFilter, "", "PASSWORD", true, logger)
	assert.Error(t, err)

	_, err = NewPorkbunProvider(&domainFilter, "KEY", "", true, logger)
	assert.Error(t, err)

	emptyDomainFilter := []string{}
	_, err = NewPorkbunProvider(&emptyDomainFilter, "KEY", "PASSWORD", true, logger)
	assert.Error(t, err)

}

func testApplyChanges(t *testing.T) {
	domainFilter := []string{"example.com"}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	p, _ := NewPorkbunProvider(&domainFilter, "KEY", "PASSWORD", true, logger)
	changes1 := &plan.Changes{
		Create:    []*endpoint.Endpoint{},
		Delete:    []*endpoint.Endpoint{},
		UpdateNew: []*endpoint.Endpoint{},
		UpdateOld: []*endpoint.Endpoint{},
	}

	// No Changes
	err := p.ApplyChanges(context.TODO(), changes1)
	assert.NoError(t, err)

	// Changes
	changes2 := &plan.Changes{
		Create: []*endpoint.Endpoint{
			{
				DNSName:    "api.example.com",
				RecordType: "A",
			},
			{
				DNSName:    "api.baz.com",
				RecordType: "TXT",
			}},
		Delete: []*endpoint.Endpoint{
			{
				DNSName:    "api.example.com",
				RecordType: "A",
			},
			{
				DNSName:    "api.baz.com",
				RecordType: "TXT",
			}},
		UpdateNew: []*endpoint.Endpoint{
			{
				DNSName:    "api.example.com",
				RecordType: "A",
			},
			{
				DNSName:    "api.baz.com",
				RecordType: "TXT",
			}},
		UpdateOld: []*endpoint.Endpoint{
			{
				DNSName:    "api.example.com",
				RecordType: "A",
			},
			{
				DNSName:    "api.baz.com",
				RecordType: "TXT",
			}},
	}

	err = p.ApplyChanges(context.TODO(), changes2)
	assert.NoError(t, err)

}

// testApplyChangesRetrieveRecordsError verifies that ApplyChanges aborts when
// retrieving the existing records fails (e.g. a Porkbun 503). Previously the
// error was only logged and the apply continued with an empty record list, so
// every record ID resolved empty and the apply failed later with
// "unable to parse record ID" instead of reporting the retrieval failure.
func testApplyChangesRetrieveRecordsError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/ping"):
			_, _ = w.Write([]byte(`{"status":"SUCCESS","yourIp":"127.0.0.1"}`))
		case strings.Contains(r.URL.Path, "/dns/retrieve/"):
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"ERROR","message":"service unavailable"}`))
		case strings.Contains(r.URL.Path, "/dns/create/"):
			_, _ = w.Write([]byte(`{"status":"SUCCESS","id":1}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	baseURL, err := url.Parse(server.URL)
	assert.NoError(t, err)

	p := &PorkbunProvider{
		client: &pb.Client{
			BaseURL:    baseURL.JoinPath("api", "json", "v3"),
			HTTPClient: server.Client(),
		},
		domainFilter: endpoint.NewDomainFilter([]string{"example.com"}),
		logger:       slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})),
	}

	changes := &plan.Changes{
		Create: []*endpoint.Endpoint{
			{
				DNSName:    "foo.example.com",
				RecordType: endpoint.RecordTypeA,
				Targets:    endpoint.Targets{"5.5.5.5"},
			},
		},
	}

	err = p.ApplyChanges(context.TODO(), changes)
	assert.ErrorContains(t, err, "unable to get DNS records for domain 'example.com'")
}

func testRecords(t *testing.T) {
	domainFilter := []string{"example.com"}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	p, _ := NewPorkbunProvider(&domainFilter, "KEY", "PASSWORD", true, logger)
	ep, err := p.Records(context.TODO())
	assert.Equal(t, []*endpoint.Endpoint{}, ep)
	assert.NoError(t, err)
}
