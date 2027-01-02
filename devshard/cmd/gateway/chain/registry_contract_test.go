package chain

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const registryFixtureDirectory = "testdata/registry"

func readRegistryFixture(t *testing.T, name string) []byte {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(registryFixtureDirectory, name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	assertNoEmptyValue(t, name, content)
	return content
}

func assertNoEmptyValue(t *testing.T, name string, document []byte) {
	t.Helper()
	var decoded any
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatalf("fixture %s is not JSON: %v", name, err)
	}
	var walk func(path string, value any)
	walk = func(path string, value any) {
		switch typed := value.(type) {
		case map[string]any:
			if len(typed) == 0 {
				t.Errorf("fixture %s: %s is an empty object", name, path)
			}
			for key, child := range typed {
				walk(path+"."+key, child)
			}
		case []any:
			if len(typed) == 0 {
				t.Errorf("fixture %s: %s is an empty array", name, path)
			}
			for index, child := range typed {
				walk(fmt.Sprintf("%s[%d]", path, index), child)
			}
		case nil:
			t.Errorf("fixture %s: %s is null", name, path)
		default:
			if reflect.ValueOf(typed).IsZero() {
				t.Errorf("fixture %s: %s is %v, a zero value", name, path, typed)
			}
		}
	}
	walk("$", decoded)
}

func assertSameJSON(t *testing.T, got, want []byte) {
	t.Helper()
	var gotValue, wantValue any
	if err := json.Unmarshal(got, &gotValue); err != nil {
		t.Fatalf("got is not JSON: %v: %s", err, got)
	}
	if err := json.Unmarshal(want, &wantValue); err != nil {
		t.Fatalf("want is not JSON: %v: %s", err, want)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		t.Fatalf("JSON differs\n got: %s\nwant: %s", got, want)
	}
}

func assertTagsAreFixtureKeys(t *testing.T, structType reflect.Type, fixtureObject any) {
	t.Helper()
	object, isObject := fixtureObject.(map[string]any)
	if !isObject {
		t.Fatalf("fixture value %v is not an object", fixtureObject)
	}
	tags := make([]string, 0, structType.NumField())
	for index := range structType.NumField() {
		tags = append(tags, strings.Split(structType.Field(index).Tag.Get("json"), ",")[0])
	}
	if got, want := slices.Sorted(slices.Values(tags)), slices.Sorted(maps.Keys(object)); !slices.Equal(got, want) {
		t.Fatalf("%s has json keys %v, the contract's schema has %v", structType, got, want)
	}
}

func decodeLoosely(t *testing.T, document []byte) any {
	t.Helper()
	var decoded any
	if err := json.Unmarshal(document, &decoded); err != nil {
		t.Fatal(err)
	}
	return decoded
}

// Test flow:
//  1. Load the register_instance message of the contract's schema, every field set.
//  2. Assert the gateway's registration has exactly the schema's keys, then decode the fixture into it.
//  3. Register that instance through a client with a fake transport whose tx is committed.
//  4. Assert the broadcast message equals the contract's message field for field, and attaches no funds.
func TestRegisterInstanceSendsTheContractsMessageWithoutFunds(t *testing.T) {
	fixture := readRegistryFixture(t, "register_instance.json")
	assertTagsAreFixtureKeys(t, reflect.TypeFor[RegistryRegistration](), decodeLoosely(t, fixture).(map[string]any)["register_instance"])
	var execute registerInstanceExecute
	if err := json.Unmarshal(fixture, &execute); err != nil {
		t.Fatal(err)
	}
	transport := newFakeTransport()
	answerEveryBroadcast(transport, TxResult{})
	client := newFakeTxClient(t, transport)

	if err := client.RegisterInstance(context.Background(), fixedSigner(t), fixedContract, execute.RegisterInstance); err != nil {
		t.Fatalf("RegisterInstance() = %v", err)
	}

	if len(transport.broadcast) != 1 {
		t.Fatalf("broadcasts = %d, want 1", len(transport.broadcast))
	}
	_, message := executeMessageOf(t, transport.broadcast[0])
	assertSameJSON(t, message.Msg, fixture)
	if len(message.Funds) != 0 {
		t.Fatalf("funds = %v, the contract refuses any", message.Funds)
	}
}

// Test flow:
//  1. Load the members_of query of the contract's schema, every field set.
//  2. Assert the gateway's query arguments have exactly the schema's keys, then decode the fixture into the query.
//  3. Assert encoding the query again gives the contract's JSON.
func TestMembersOfQueryEncodesTheContractsSchema(t *testing.T) {
	fixture := readRegistryFixture(t, "members_of_query.json")
	assertTagsAreFixtureKeys(t, reflect.TypeFor[membersOfArguments](), decodeLoosely(t, fixture).(map[string]any)["members_of"])
	var query membersOfQuery
	if err := json.Unmarshal(fixture, &query); err != nil {
		t.Fatal(err)
	}

	encoded, err := json.Marshal(query)
	if err != nil {
		t.Fatal(err)
	}

	assertSameJSON(t, encoded, fixture)
}

// Test flow:
//  1. Load the MembersOf reply of the contract's schema, every field of every instance set.
//  2. Assert every instance in it has exactly the keys of the gateway's instance.
//  3. Decode it with the gateway's decoder.
//  4. Assert the decoded members, encoded back to the contract's tuple form, equal the reply: no field was dropped or left zero.
func TestMembersOfReplyOfTheContractsSchemaDecodesEveryField(t *testing.T) {
	fixture := readRegistryFixture(t, "members_of_response.json")
	for _, tuple := range decodeLoosely(t, fixture).([]any) {
		for _, instance := range tuple.([]any)[1].([]any) {
			assertTagsAreFixtureKeys(t, reflect.TypeFor[RegistryInstance](), instance)
		}
	}

	members, err := decodeRegistryMembers(fixture)
	if err != nil {
		t.Fatalf("decodeRegistryMembers() = %v", err)
	}

	tuples := make([][registryMemberTupleLength]any, 0, len(members))
	for _, member := range members {
		tuples = append(tuples, [registryMemberTupleLength]any{member.Address, member.Instances})
	}
	encoded, err := json.Marshal(tuples)
	if err != nil {
		t.Fatal(err)
	}
	assertSameJSON(t, encoded, fixture)
}
