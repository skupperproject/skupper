package network

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/skupperproject/skupper/pkg/apis/skupper/v2alpha1"
	"gotest.tools/v3/assert"
)

func createTestSkupperStatus() *SkupperStatus {
	var networkStatus NetworkStatusInfo
	jsonTest := "{\"addresses\":[{\"recType\":\"ADDRESS\",\"identity\":\"8184b711-75c7-46f8-a64f-6374434e0d0b\",\"startTime\":1696200453171254,\"endTime\":0,\"name\":\"backend:8080\",\"protocol\":\"tcp\",\"listenerCount\":2,\"connectorCount\":1}],\"siteStatus\":[{\"site\":{\"recType\":\"SITE\",\"identity\":\"9c88f6dc-ae0e-4dad-956b-def9737b095f\",\"startTime\":1696195725000000,\"endTime\":0,\"source\":\"9c88f6dc-ae0e-4dad-956b-def9737b095f\",\"platform\":\"kubernetes\",\"name\":\"public1\",\"nameSpace\":\"public1\",\"siteVersion\":\"5a16a97\",\"policy\":\"disabled\"},\"routerStatus\":[{\"router\":{\"recType\":\"ROUTER\",\"identity\":\"j97sp:0\",\"parent\":\"9c88f6dc-ae0e-4dad-956b-def9737b095f\",\"startTime\":1696195912209992,\"endTime\":0,\"source\":\"j97sp:0\",\"name\":\"0/public1-skupper-router-5945f87d48-j97sp\",\"namespace\":\"public1\",\"imageName\":\"skupper-router\",\"imageVersion\":\"latest\",\"hostname\":\"skupper-router-5945f87d48-j97sp\",\"buildVersion\":\"abf0523351acc25de50c9d15557847d0c679cd83\"},\"links\":[{\"recType\":\"LINK\",\"identity\":\"j97sp:1\",\"parent\":\"j97sp:0\",\"startTime\":1696195946862535,\"endTime\":0,\"source\":\"j97sp:0\",\"mode\":\"interior\",\"name\":\"public2-skupper-router-6d5cb849dd-2hrrk\",\"direction\":\"incoming\"}],\"listeners\":[{\"recType\":\"LISTENER\",\"identity\":\"j97sp:12\",\"parent\":\"j97sp:0\",\"startTime\":1696200453261051,\"endTime\":0,\"source\":\"j97sp:0\",\"name\":\"backend:8080\",\"destHost\":\"0.0.0.0\",\"destPort\":\"1027\",\"protocol\":\"tcp\",\"address\":\"backend:8080\",\"addressId\":\"8184b711-75c7-46f8-a64f-6374434e0d0b\"}],\"connectors\":[{\"recType\":\"CONNECTOR\",\"identity\":\"j97sp:11\",\"parent\":\"j97sp:0\",\"startTime\":1696200453259514,\"endTime\":0,\"source\":\"j97sp:0\",\"destHost\":\"10.244.0.34\",\"destPort\":\"8080\",\"protocol\":\"tcp\",\"address\":\"backend:8080\",\"target\":\"backend-778cb759c9-thbsv\",\"addressId\":\"8184b711-75c7-46f8-a64f-6374434e0d0b\"}]}]},{\"site\":{\"recType\":\"SITE\",\"identity\":\"429c2780-003d-44cc-9a91-4139885c7d20\",\"startTime\":1696195811000000,\"endTime\":0,\"source\":\"429c2780-003d-44cc-9a91-4139885c7d20\",\"platform\":\"kubernetes\",\"name\":\"public2\",\"nameSpace\":\"public2\",\"siteVersion\":\"5a16a97\",\"policy\":\"disabled\"},\"routerStatus\":[{\"router\":{\"recType\":\"ROUTER\",\"identity\":\"2hrrk:0\",\"parent\":\"429c2780-003d-44cc-9a91-4139885c7d20\",\"startTime\":1696195907837396,\"endTime\":0,\"source\":\"2hrrk:0\",\"name\":\"0/public2-skupper-router-6d5cb849dd-2hrrk\",\"namespace\":\"public2\",\"imageName\":\"skupper-router\",\"imageVersion\":\"latest\",\"hostname\":\"skupper-router-6d5cb849dd-2hrrk\",\"buildVersion\":\"abf0523351acc25de50c9d15557847d0c679cd83\"},\"links\":[{\"recType\":\"LINK\",\"identity\":\"2hrrk:16\",\"parent\":\"2hrrk:0\",\"startTime\":1696195946234499,\"endTime\":0,\"source\":\"2hrrk:0\",\"mode\":\"interior\",\"name\":\"public1-skupper-router-5945f87d48-j97sp\",\"linkCost\":1,\"direction\":\"outgoing\"}],\"listeners\":[{\"recType\":\"LISTENER\",\"identity\":\"2hrrk:23\",\"parent\":\"2hrrk:0\",\"startTime\":1696200453171254,\"endTime\":0,\"source\":\"2hrrk:0\",\"name\":\"backend:8080\",\"destHost\":\"0.0.0.0\",\"destPort\":\"1027\",\"protocol\":\"tcp\",\"address\":\"backend:8080\",\"addressId\":\"8184b711-75c7-46f8-a64f-6374434e0d0b\"}],\"connectors\":null}]}]}\n"
	_ = json.Unmarshal([]byte(jsonTest), &networkStatus)

	return &SkupperStatus{NetworkStatus: &networkStatus}

}

func TestExtractSiteRecordsStableOrder(t *testing.T) {
	status := NetworkStatusInfo{SiteStatus: []SiteStatusInfo{
		{Site: SiteInfo{Identity: "z", Name: "west", Namespace: "west-ns", Platform: "kubernetes", Version: "2.3.0"}, RouterStatus: []RouterStatusInfo{
			{Links: []LinkInfo{{Name: "upstream", Peer: "east-ap", Status: "up"}},
				Connectors: []ConnectorInfo{{Address: "zebra", DestHost: "z-host"}, {Address: "apple", DestHost: "backend"}},
				Listeners:  []ListenerInfo{{Address: "zebra", Name: "z-listener"}}},
			{Links: []LinkInfo{{Name: "upstream", Peer: "east-ap", Status: "down"}},
				Connectors: []ConnectorInfo{{Address: "zebra", DestHost: "a-host"}, {Address: "apple", DestHost: "backend"}},
				Listeners:  []ListenerInfo{{Address: "zebra", Name: "a-listener"}, {Address: "zebra", Name: "z-listener"}}},
		}},
		{Site: SiteInfo{Identity: "a", Name: "east"}, RouterStatus: []RouterStatusInfo{{AccessPoints: []RouterAccessInfo{{Identity: "east-ap"}}}}},
	}}
	want := []v2alpha1.SiteRecord{
		{Id: "a", Name: "east"},
		{Id: "z", Name: "west", Namespace: "west-ns", Platform: "kubernetes", Version: "2.3.0",
			Links: []v2alpha1.LinkRecord{
				{Name: "upstream", RemoteSiteId: "a", RemoteSiteName: "east", Operational: false},
				{Name: "upstream", RemoteSiteId: "a", RemoteSiteName: "east", Operational: true},
			},
			Services: []v2alpha1.ServiceRecord{
				{RoutingKey: "apple", Connectors: []string{"backend", "backend"}},
				{RoutingKey: "zebra", Connectors: []string{"a-host", "z-host"}, Listeners: []string{"a-listener", "z-listener", "z-listener"}},
			}},
	}
	// Observer list order and Go map iteration must not change published status.
	// Keep duplicate HA records: ordering normalization must not deduplicate.
	for range 32 {
		assert.DeepEqual(t, ExtractSiteRecords(status), want)
		slices.Reverse(status.SiteStatus)
		for i := range status.SiteStatus {
			slices.Reverse(status.SiteStatus[i].RouterStatus)
			for j := range status.SiteStatus[i].RouterStatus {
				router := &status.SiteStatus[i].RouterStatus[j]
				slices.Reverse(router.Links)
				slices.Reverse(router.Connectors)
				slices.Reverse(router.Listeners)
			}
		}
	}
}

func TestGetServiceSitesMap(t *testing.T) {

	skupperStatus := createTestSkupperStatus()

	results := skupperStatus.GetServiceSitesMap()
	expectedService := "backend:8080"
	expectedSite1 := "9c88f6dc-ae0e-4dad-956b-def9737b095f"
	expectedNamespace1 := "public1"
	expectedSite2 := "429c2780-003d-44cc-9a91-4139885c7d20"
	expectedNamespace2 := "public2"

	assert.Check(t, len(results) == 1)

	for key, value := range results {

		assert.Equal(t, key, expectedService)
		assert.Check(t, len(value) == 2)

		for _, site := range value {
			if site.Site.Namespace == expectedNamespace1 {
				assert.Equal(t, site.Site.Identity, expectedSite1)
			} else if site.Site.Namespace == expectedNamespace2 {
				assert.Equal(t, site.Site.Identity, expectedSite2)
			} else {
				t.Errorf("unexpected site for this test")
			}
		}
	}

}

func TestGetSiteTargetsMap(t *testing.T) {
	skupperStatus := createTestSkupperStatus()

	expectedSite1 := "9c88f6dc-ae0e-4dad-956b-def9737b095f"
	expectedSite2 := "429c2780-003d-44cc-9a91-4139885c7d20"
	expectedService := "backend:8080"

	result := skupperStatus.GetSiteTargetMap()

	assert.Check(t, result[expectedSite2] == nil)
	assert.Check(t, result[expectedSite1][expectedService][0].Address == expectedService)

}

func TestGetRouterSiteMap(t *testing.T) {
	skupperStatus := createTestSkupperStatus()

	expectedRouter1 := "public1-skupper-router-5945f87d48-j97sp"
	expectedSite1 := "9c88f6dc-ae0e-4dad-956b-def9737b095f"
	expectedRouter2 := "public2-skupper-router-6d5cb849dd-2hrrk"
	expectedSite2 := "429c2780-003d-44cc-9a91-4139885c7d20"

	results := skupperStatus.GetRouterSiteMap()

	assert.Equal(t, len(results), 2)
	assert.Check(t, results[expectedRouter1].Site.Identity == expectedSite1)
	assert.Check(t, results[expectedRouter2].Site.Identity == expectedSite2)

}

func TestGetSiteById(t *testing.T) {
	skupperStatus := createTestSkupperStatus()
	siteId := "9c88f6dc-ae0e-4dad-956b-def9737b095f"
	expectedNamespace := "public1"

	result := skupperStatus.GetSiteById(siteId)

	assert.Check(t, result.Site.Identity == siteId)
	assert.Check(t, result.Site.Namespace == expectedNamespace)

}

func TestGetSiteLinkMapPerRouter(t *testing.T) {
	skupperStatus := createTestSkupperStatus()

	link := LinkInfo{
		Name: "public2-skupper-router-6d5cb849dd-2hrrk",
	}

	router := &RouterStatusInfo{

		Router: RouterInfo{
			Name:      "public1-skupper-router-5945f87d48-j97sp",
			Namespace: "public1",
		},

		Links: []LinkInfo{link},
	}
	site := &SiteInfo{
		Identity:  "9c88f6dc-ae0e-4dad-956b-def9737b095f",
		Namespace: "public1",
	}

	expectedLinks := map[string]LinkInfo{
		"429c2780-003d-44cc-9a91-4139885c7d20(public2)": {Name: "public2-skupper-router-6d5cb849dd-2hrrk"},
	}
	result := skupperStatus.GetSiteLinkMapPerRouter(router, site)

	assert.DeepEqual(t, result, expectedLinks)

}

func TestLinkBelongsToSameSite(t *testing.T) {
	skupperStatus := createTestSkupperStatus()

	// Add test data to skupperStatus

	linkName := "public2-skupper-router-6d5cb849dd-2hrrk"
	siteId := "429c2780-003d-44cc-9a91-4139885c7d20"
	routerSiteMap := skupperStatus.GetRouterSiteMap()

	result := skupperStatus.LinkBelongsToSameSite(linkName, siteId, routerSiteMap)

	assert.Check(t, result == true)

}

func TestRemoveLinksFromSameSite(t *testing.T) {
	skupperStatus := createTestSkupperStatus()

	link := LinkInfo{
		Name: "public2-skupper-router-6d5cb849dd-2hrrk",
	}
	linkToSameSite := LinkInfo{
		Name: "public1-skupper-router-5945f87d48-j97sp",
	}
	router := RouterStatusInfo{

		Router: RouterInfo{
			Name:      "public1-skupper-router-5945f87d48-j97sp",
			Namespace: "public1",
		},

		Links: []LinkInfo{link, linkToSameSite},
	}
	site := SiteInfo{
		Identity:  "9c88f6dc-ae0e-4dad-956b-def9737b095f",
		Namespace: "public1",
	}

	result := skupperStatus.RemoveLinksFromSameSite(router, site)

	assert.DeepEqual(t, result, []LinkInfo{link})

}

func TestHasMatchingPair(t *testing.T) {
	networkStatus := NetworkStatusInfo{
		Addresses: []AddressInfo{
			{
				Name:           "backend-match",
				ListenerCount:  1,
				ConnectorCount: 1,
			},
			{
				Name:           "backend-no-listener",
				ListenerCount:  0,
				ConnectorCount: 1,
			},
			{
				Name:           "backend-no-connector",
				ListenerCount:  1,
				ConnectorCount: 0,
			},
		},
	}
	scenarios := []struct {
		address       string
		expectedMatch bool
	}{
		{
			address:       "backend-match",
			expectedMatch: true,
		},
		{
			address:       "backend-no-listener",
			expectedMatch: false,
		},
		{
			address:       "backend-no-connector",
			expectedMatch: false,
		},
		{
			address:       "invalid-address",
			expectedMatch: false,
		},
	}
	for _, scenario := range scenarios {
		assert.Equal(t, scenario.expectedMatch, HasMatchingPair(networkStatus, scenario.address))
	}
}
