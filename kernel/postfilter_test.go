package kernel

import (
	"context"
	"slices"
	"testing"

	"github.com/tradalab/scorix/fault"
)

type listedDoc struct {
	ID    int64  `json:"id"`
	Title string `json:"title"`
}

type listedDocs struct {
	Tags          []string     `json:"tags"`
	Owners        []listedUser `json:"owners"`
	Docs          []*listedDoc `json:"docs"`
	NextPageToken string       `json:"nextPageToken"`
}

type listedUser struct {
	Name string `json:"name"`
}

type onePolicy struct{ grants []string }

func (o onePolicy) Allow(context.Context, Principal, string) error { return nil }

func (o onePolicy) AllowOn(_ context.Context, _ Principal, permission string, r Resource) error {
	if slices.Contains(o.grants, r.Type+":"+r.ID) {
		return nil
	}
	return fault.Errorf(fault.CodeDenied, "this call needs %s", permission)
}

var listRule = Rule{Permission: "doc.read", ResourceList: "doc"}

func checked() context.Context {
	return WithFilter(context.Background(), Filter{Kind: FilterCheck})
}

func ids(res *listedDocs) []int64 {
	var out []int64
	for _, d := range res.Docs {
		out = append(out, d.ID)
	}
	return out
}

func TestAPostFilteredIPCResultKeepsOnlyTheElementsThePolicyAllows(t *testing.T) {
	res := &listedDocs{Tags: []string{"x"}, Owners: []listedUser{{"ana"}}, Docs: []*listedDoc{{ID: 1}, {ID: 2}, {ID: 3}}}
	if err := listRule.PostFilter(checked(), Principal{}, onePolicy{[]string{"doc:3"}}, res); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(res), []int64{3}) || len(res.Owners) != 1 {
		t.Fatalf("docs %v, owners %v", ids(res), res.Owners)
	}
}

func TestPostFilterLeavesAListingWithAPlannedFilterAlone(t *testing.T) {
	res := &listedDocs{Docs: []*listedDoc{{ID: 1}, {ID: 2}}}
	ctx := WithFilter(context.Background(), Filter{Kind: FilterIDs, IDs: []string{"1"}})
	if err := listRule.PostFilter(ctx, Principal{}, onePolicy{}, res); err != nil || len(res.Docs) != 2 {
		t.Fatalf("%v, %v", err, ids(res))
	}
}

func TestAPostFilteredResultWithNoListOfResourcesFailsClosed(t *testing.T) {
	res := &listedDocs{Owners: []listedUser{{"ana"}}}
	err := Rule{Permission: "doc.read", ResourceList: "doc", Resource: ResourceRef{Type: "doc", Field: "slug"}}.PostFilter(checked(), Principal{}, onePolicy{}, res)
	if fault.CodeOf(err) != fault.CodeInternal {
		t.Fatalf("%v, want internal", err)
	}
}

func TestThePostFilterKeyIsIDUnlessTheRuleNamesTheListedTypeItself(t *testing.T) {
	cases := []struct {
		rule Rule
		want string
	}{
		{Rule{ResourceList: "doc"}, "id"},
		{Rule{ResourceList: "doc", Resource: ResourceRef{Type: "folder", Field: "folder_id"}}, "id"},
		{Rule{ResourceList: "doc", Resource: ResourceRef{Type: "doc", Field: "slug"}}, "slug"},
	}
	for _, c := range cases {
		if got := c.rule.ElementField(); got != c.want {
			t.Errorf("%+v: %q, want %q", c.rule, got, c.want)
		}
	}
}

func TestAPolicyThatDecidesOnNoResourceCannotPostFilter(t *testing.T) {
	res := &listedDocs{Docs: []*listedDoc{{ID: 1}}}
	err := listRule.PostFilter(checked(), Principal{}, PolicyFunc(func(context.Context, Principal, string) error { return nil }), res)
	if fault.CodeOf(err) != fault.CodeInternal || len(res.Docs) != 1 {
		t.Fatalf("%v, %v", err, ids(res))
	}
}

func TestAListFilteredByItsHandlerIsAdmittedWithoutAGlobalGrantAndNotPostFiltered(t *testing.T) {
	pol := &resourcePol{filter: Filter{Kind: FilterCheck}}
	rule := Rule{Permission: "connection.read", ResourceList: "connection", FilterInHandler: true}
	ctx, err := rule.AdmitRequest(context.Background(), ana, pol)
	if err != nil {
		t.Fatalf("a caller with grants only was refused: %v", err)
	}
	if f, ok := FilterFrom(ctx); !ok || f.Kind != FilterCheck {
		t.Fatalf("the handler got no filter: %+v %v", f, ok)
	}
	if !slices.Equal(pol.asked, []string{"plan connection.read connection"}) {
		t.Fatalf("asked %v, want only the plan", pol.asked)
	}
	res := &listedDocs{Docs: []*listedDoc{{ID: 1}, {ID: 2}}}
	if err := rule.PostFilter(ctx, ana, pol, res); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(ids(res), []int64{1, 2}) || len(pol.asked) != 1 {
		t.Fatalf("the handler's own listing was checked again: %v, asked %v", ids(res), pol.asked)
	}
}
