package costnative

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const contractPath = "testdata/public.v1.json"

func TestContractSHA256IsTheContractsDigest(t *testing.T) {
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != ContractSHA256 {
		t.Fatalf("ContractSHA256 is not the digest of %s", contractPath)
	}
}

type node = map[string]any

// contract is the Public API document, read as plain JSON so that this test shares nothing with the
// generator it checks.
type contract struct{ root node }

type contractOperation struct {
	id, method, path string
	source           node
}

func loadContract(t *testing.T) contract {
	t.Helper()
	raw, err := os.ReadFile(contractPath)
	if err != nil {
		t.Fatal(err)
	}
	var c contract
	if err := json.Unmarshal(raw, &c.root); err != nil {
		t.Fatal(err)
	}
	return c
}

func at(n any, keys ...string) any {
	for _, key := range keys {
		object, _ := n.(node)
		n = object[key]
	}
	return n
}

func (c contract) operations() []contractOperation {
	var all []contractOperation
	for path, item := range at(c.root, "paths").(node) {
		for method, source := range item.(node) {
			op := source.(node)
			all = append(all, contractOperation{op["operationId"].(string), strings.ToUpper(method), path, op})
		}
	}
	slices.SortFunc(all, func(a, b contractOperation) int { return strings.Compare(a.id, b.id) })
	return all
}

// schema follows a reference, and the list of one that stands around a nullable reference.
func (c contract) schema(n node) (schema node, name string, nullable bool) {
	for {
		if n["nullable"] == true {
			nullable = true
		}
		if ref, ok := n["$ref"].(string); ok {
			name = strings.TrimPrefix(ref, "#/components/schemas/")
			n = at(c.root, "components", "schemas", name).(node)
			continue
		}
		wrapped := false
		for _, key := range []string{"oneOf", "allOf"} {
			if list, ok := n[key].([]any); ok {
				n, wrapped = list[0].(node), true
				break
			}
		}
		if !wrapped {
			return n, name, nullable
		}
	}
}

// sample is a value of the schema with every property it has. With nulls, every property that can be
// null is, and every one that can be left out is.
func (c contract) sample(n node, nulls bool, within ...string) any {
	schema, name, nullable := c.schema(n)
	if nullable && (nulls || slices.Contains(within, name)) {
		return nil
	}
	if name != "" {
		within = append(slices.Clone(within), name)
	}
	for _, key := range []string{"enum", "x-extensible-enum"} {
		if values, ok := schema[key].([]any); ok {
			return values[len(values)-1]
		}
	}
	switch schema["type"] {
	case "string":
		switch schema["format"] {
		case "date":
			return "2026-01-02"
		case "date-time":
			return "2026-01-02T03:04:05.000006Z"
		case "decimal":
			return "12.50000000"
		}
		return "text"
	case "integer":
		return float64(7)
	case "number":
		return 1.5
	case "boolean":
		return true
	case "array":
		items := schema["items"].(node)
		if _, item, _ := c.schema(items); item != "" && slices.Contains(within, item) {
			return []any{}
		}
		return []any{c.sample(items, nulls, within...)}
	case "object":
		object := node{}
		properties, ok := schema["properties"].(node)
		if !ok {
			values, _ := schema["additionalProperties"].(node)
			return node{"key": c.sample(values, nulls, within...)}
		}
		for key, property := range properties {
			if nulls && !slices.Contains(list(schema["required"]), any(key)) {
				continue
			}
			object[key] = c.sample(property.(node), nulls, within...)
		}
		return object
	}
	return node{"any": "json"}
}

func list(n any) []any {
	values, _ := n.([]any)
	return values
}

func (o contractOperation) parameters(place string) []node {
	var found []node
	for _, p := range list(o.source["parameters"]) {
		if p.(node)["in"] == place {
			found = append(found, p.(node))
		}
	}
	return found
}

func (o contractOperation) takesHeader(name string) bool {
	return slices.ContainsFunc(o.parameters("header"), func(p node) bool { return p["name"] == name })
}

func (o contractOperation) bodyContent() node {
	content, _ := at(o.source, "requestBody", "content").(node)
	return content
}

func (o contractOperation) success() (status int, response node) {
	for code, r := range o.source["responses"].(node) {
		if strings.HasPrefix(code, "2") {
			_, _ = fmt.Sscan(code, &status)
			return status, r.(node)
		}
	}
	return 0, nil
}

// answer is the schema of the operation's success, nil when it answers nothing.
func (o contractOperation) answer() node {
	_, response := o.success()
	schema, _ := at(response, "content", "application/json", "schema").(node)
	return schema
}

// method finds the client's method for an operation id, whose initialisms Go writes in capitals.
func method(c *Client, id string) (reflect.Value, bool) {
	client := reflect.ValueOf(c)
	for i := range client.NumMethod() {
		if strings.EqualFold(client.Type().Method(i).Name, id) {
			return client.Method(i), true
		}
	}
	return reflect.Value{}, false
}

// pathID holds every character that must not reach the path as it is.
const pathID = "a/b?c %d"

// arguments are what a method takes for the operation, filled from the document: ids for the path, the
// query's samples, and the body's.
func (c contract) arguments(t *testing.T, op contractOperation, m reflect.Value, id string, nulls bool, opts ...RequestOption) []reflect.Value {
	t.Helper()
	var args []reflect.Value
	for i := range m.Type().NumIn() - 1 {
		typ := m.Type().In(i)
		value := reflect.New(typ)
		switch into := value.Interface().(type) {
		case *context.Context:
			*into = context.Background()
		case *string:
			*into = id
		case *[]byte:
			*into = []byte("raw")
		case *[]UploadFile:
			*into = []UploadFile{{Name: "costs.csv", Content: strings.NewReader("a,b\n1,2\n")}}
		default:
			if strings.HasSuffix(typ.Name(), "Params") {
				c.fillParams(t, op, value.Elem())
				break
			}
			raw, err := json.Marshal(c.sample(at(op.bodyContent(), "application/json", "schema").(node), nulls))
			if err != nil {
				t.Fatal(err)
			}
			strict := json.NewDecoder(bytes.NewReader(raw))
			strict.DisallowUnknownFields()
			if err := strict.Decode(value.Interface()); err != nil {
				t.Fatalf("%s does not hold the document's body: %v", typ, err)
			}
		}
		args = append(args, value.Elem())
	}
	for _, opt := range opts {
		args = append(args, reflect.ValueOf(opt))
	}
	return args
}

func (c contract) fillParams(t *testing.T, op contractOperation, params reflect.Value) {
	t.Helper()
	declared := op.parameters("query")
	if len(declared) != params.NumField() {
		t.Errorf("%s has %d fields, the document %d query parameters", params.Type(), params.NumField(), len(declared))
	}
	for _, parameter := range declared {
		name := parameter["name"].(string)
		field := params.FieldByNameFunc(func(field string) bool { return strings.EqualFold(field, name) })
		if !field.IsValid() {
			t.Errorf("%s has no field for %s", params.Type(), name)
			continue
		}
		raw, _ := json.Marshal(c.sample(parameter["schema"].(node), false))
		if err := json.Unmarshal(raw, field.Addr().Interface()); err != nil {
			t.Errorf("%s.%s does not hold %s: %v", params.Type(), name, raw, err)
		}
	}
}

func (c contract) wantedQuery(op contractOperation) url.Values {
	want := url.Values{}
	for _, parameter := range op.parameters("query") {
		value := c.sample(parameter["schema"].(node), false)
		values, ok := value.([]any)
		if !ok {
			values = []any{value}
		}
		for _, v := range values {
			want.Add(parameter["name"].(string), fmt.Sprint(v))
		}
	}
	return want
}

type received struct {
	*http.Request
	body []byte
}

// serve answers the operation's success with the given body, and hands out what it received.
func (o contractOperation) serve(t *testing.T, body any) (*Client, func() []received) {
	t.Helper()
	status, _ := o.success()
	got := make(chan received, 8)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got <- received{r, raw}
		w.Header().Set("ETag", `"9"`)
		if o.answer() == nil {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return newTestClient(t, "key", WithBaseURL(srv.URL), WithMaxRetries(0)), func() []received {
		var all []received
		for len(got) > 0 {
			all = append(all, <-got)
		}
		return all
	}
}

func outcome(results []reflect.Value) (answer any, err error) {
	err, _ = results[len(results)-1].Interface().(error)
	if len(results) > 1 {
		answer = results[0].Interface()
	}
	return answer, err
}

func asJSON(t *testing.T, value any) any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var plain any
	if err := json.Unmarshal(raw, &plain); err != nil {
		t.Fatal(err)
	}
	return plain
}

// withoutNulls drops the properties that are null, which the client's types leave out.
func withoutNulls(value any) any {
	switch v := value.(type) {
	case node:
		kept := node{}
		for key, inner := range v {
			if inner != nil {
				kept[key] = withoutNulls(inner)
			}
		}
		return kept
	case []any:
		kept := make([]any, len(v))
		for i, inner := range v {
			kept[i] = withoutNulls(inner)
		}
		return kept
	}
	return value
}

func wantJSON(t *testing.T, what string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		g, _ := json.MarshalIndent(got, "", " ")
		w, _ := json.MarshalIndent(want, "", " ")
		t.Errorf("%s\n%s\nwant\n%s", what, g, w)
	}
}

// Every operation of the document has a method that sends what the document says and keeps all of what
// it answers: the route with its ids escaped, each query parameter, the whole body, each header an
// option carries, every field of the answer, and its ETag.
func TestEveryOperationHasAMethodThatSendsAndKeepsAllOfIt(t *testing.T) {
	c := loadContract(t)
	operations := c.operations()
	if len(operations) < 200 {
		t.Fatalf("the document has %d operations", len(operations))
	}
	for _, op := range operations {
		for _, nulls := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s nulls=%v", op.id, nulls), func(t *testing.T) {
				if op.source["x-internal"] == true {
					if _, ok := method(&Client{}, op.id); ok {
						t.Errorf("a method for %s %s, which the document marks internal", op.method, op.path)
					}
					return
				}
				var answer any
				if op.answer() != nil {
					answer = c.sample(op.answer(), nulls)
				}
				client, requests := op.serve(t, answer)
				m, ok := method(client, op.id)
				if !ok {
					t.Fatalf("no method for %s %s", op.method, op.path)
				}
				var opts []RequestOption
				if op.takesHeader("If-Match") {
					opts = append(opts, IfMatch(`"7"`))
				}
				if op.takesHeader("Idempotency-Key") {
					opts = append(opts, IdempotencyKey("mine"))
				}
				result, err := outcome(m.Call(c.arguments(t, op, m, pathID, nulls, opts...)))
				if err != nil {
					t.Fatal(err)
				}
				got := requests()
				if len(got) != 1 {
					t.Fatalf("sent %d requests", len(got))
				}
				c.checkRequest(t, op, got[0], nulls)
				if answer != nil {
					wantJSON(t, "the method answered", withoutNulls(asJSON(t, result)), withoutNulls(asJSON(t, answer)))
				}
				if _, response := op.success(); at(response, "headers", "ETag") != nil && result != nil {
					if etag := reflect.ValueOf(result).Elem().FieldByName("ETag"); !etag.IsValid() || etag.String() != `"9"` {
						t.Errorf("%T does not keep the ETag", result)
					}
				}
			})
		}
	}
}

func (c contract) checkRequest(t *testing.T, op contractOperation, got received, nulls bool) {
	t.Helper()
	path := regexp.MustCompile(`\{\w+\}`).ReplaceAllLiteralString(op.path, url.PathEscape(pathID))
	if got.Method != op.method || got.URL.EscapedPath() != path {
		t.Errorf("sent %s %s, want %s %s", got.Method, got.URL.EscapedPath(), op.method, path)
	}
	if query, want := got.URL.Query(), c.wantedQuery(op); !reflect.DeepEqual(query, want) {
		t.Errorf("query %v, want %v", query, want)
	}
	content := op.bodyContent()
	if len(content) == 0 {
		if len(got.body) > 0 {
			t.Errorf("sent the body %s, want none", got.body)
		}
	} else {
		media, _, _ := mime.ParseMediaType(got.Header.Get("Content-Type"))
		declared, ok := content[media]
		if !ok || len(got.body) == 0 {
			t.Fatalf("sent %d bytes of %q, want one of %v", len(got.body), media, slices.Sorted(maps.Keys(content)))
		}
		if media == "application/json" {
			var sent any
			if err := json.Unmarshal(got.body, &sent); err != nil {
				t.Fatal(err)
			}
			wantJSON(t, "the method sent", sent, asJSON(t, c.sample(at(declared, "schema").(node), nulls)))
		}
	}
	for header, want := range map[string]string{"If-Match": `"7"`, "Idempotency-Key": "mine"} {
		if !op.takesHeader(header) {
			want = ""
		}
		if sent := got.Header.Get(header); sent != want {
			t.Errorf("sent %s %q, want %q", header, sent, want)
		}
	}
}

// A path id that is empty or a dot segment would reach another route, and an option the operation does
// not take would be ignored in silence.
func TestNoOperationSendsAnIDOrAnOptionTheAPIWouldReadOtherwise(t *testing.T) {
	c := loadContract(t)
	for _, op := range c.operations() {
		client, requests := op.serve(t, nil)
		m, ok := method(client, op.id)
		if !ok {
			continue // the test above says so
		}
		refuse := func(what, id string, opts ...RequestOption) {
			if _, err := outcome(m.Call(c.arguments(t, op, m, id, false, opts...))); err == nil {
				t.Errorf("%s was not refused %s", op.id, what)
			}
		}
		if len(op.parameters("path")) > 0 {
			refuse("an empty id", "")
			refuse("a dot segment", "..")
		}
		if !op.takesHeader("If-Match") {
			refuse("IfMatch", pathID, IfMatch(`"7"`))
		}
		if !op.takesHeader("Idempotency-Key") {
			refuse("IdempotencyKey", pathID, IdempotencyKey("mine"))
		}
		if got := requests(); len(got) != 0 {
			t.Errorf("%s sent %d refused calls", op.id, len(got))
		}
	}
}

// isPage reports whether a schema is a page of a list, whatever else it holds.
func (c contract) isPage(answer node) bool {
	if answer == nil {
		return false
	}
	schema, _, _ := c.schema(answer)
	return at(schema, "properties", "links") != nil && at(schema, "properties", "data") != nil
}

// Every list has a method that walks it: AllBudgets beside ListBudgets.
func TestEveryListHasAMethodThatWalksItsPages(t *testing.T) {
	c := loadContract(t)
	walks := 0
	for _, op := range c.operations() {
		if !c.isPage(op.answer()) {
			continue
		}
		walks++
		name := "All" + regexp.MustCompile(`^[A-Z][a-z]+`).ReplaceAllString(op.id, "")
		page := c.sample(op.answer(), false).(node)
		next := c.wantedQuery(op)
		next.Set("page", "2")
		next.Set("state", "kept")
		page["links"] = node{"self": "s", "next": "https://elsewhere.test/v1/other?" + next.Encode()}
		client, requests := op.serve(t, page)
		m, ok := method(client, name)
		if !ok {
			t.Errorf("%s has no %s", op.id, name)
			continue
		}
		if m.Type().Out(0).Kind() != reflect.Func {
			t.Errorf("%s returns %s, want an iterator", name, m.Type().Out(0))
			continue
		}
		var items []any
		var failed error
		// The server answers the same page again, so the walk ends with the error for a repeated one.
		seq := m.Call(c.arguments(t, op, m, pathID, false))[0]
		for item, err := range seq.Seq2() {
			if e, _ := err.Interface().(error); e != nil {
				failed = e
				break
			}
			items = append(items, asJSON(t, item.Interface()))
		}
		got := requests()
		if len(got) != 2 || len(items) != 2 || !errors.Is(failed, errRepeatedPage) {
			t.Errorf("%s sent %d requests for %d items and ended with %v", name, len(got), len(items), failed)
			continue
		}
		wantJSON(t, name+" yielded", items[0], asJSON(t, page["data"].([]any)[0]))
		if got[1].URL.EscapedPath() != got[0].URL.EscapedPath() || got[1].URL.Query().Get("state") != "kept" {
			t.Errorf("%s read page 2 at %s", name, got[1].URL)
		}
	}
	if walks < 40 {
		t.Fatalf("found %d lists", walks)
	}
}

// Nothing on the client calls an operation the document does not have.
func TestEveryCallingMethodIsAnOperationOrWalksOne(t *testing.T) {
	c := loadContract(t)
	known := map[string]bool{}
	for _, op := range c.operations() {
		known[strings.ToLower(op.id)] = true
		if c.isPage(op.answer()) {
			known[strings.ToLower("All"+regexp.MustCompile(`^[A-Z][a-z]+`).ReplaceAllString(op.id, ""))] = true
		}
	}
	client := reflect.TypeFor[*Client]()
	for i := range client.NumMethod() {
		m := client.Method(i)
		if m.Type.NumIn() > 1 && m.Type.In(1) == reflect.TypeFor[context.Context]() && !known[strings.ToLower(m.Name)] {
			t.Errorf("Client.%s is no operation of the document", m.Name)
		}
	}
}

// The workspace a client is made for goes where the document needs one, or can narrow a call about all
// of them, and never beside the id of an object, where it would hide another workspace's.
func TestTheDefaultWorkspaceGoesOnlyWhereNoObjectNamesOne(t *testing.T) {
	c := loadContract(t)
	required := func(parameter node) bool { return parameter["required"] == true }
	for _, op := range c.operations() {
		client, requests := op.serve(t, c.sample(op.answer(), false))
		client = client.WithWorkspaceID("ws_default")
		m, ok := method(client, op.id)
		if !ok || len(op.bodyContent()) > 0 && op.bodyContent()["application/json"] == nil {
			continue
		}
		args := c.arguments(t, op, m, pathID, false)
		clearWorkspace(args)
		if _, err := outcome(m.Call(args)); err != nil {
			t.Errorf("%s: %v", op.id, err)
			continue
		}
		got := requests()[0]
		for _, parameter := range op.parameters("query") {
			if parameter["name"] != "workspaceId" {
				continue
			}
			want := ""
			if required(parameter) || len(op.parameters("path")) == 0 {
				want = "ws_default"
			}
			if sent := got.URL.Query().Get("workspaceId"); sent != want {
				t.Errorf("%s sent the workspace %q, want %q", op.id, sent, want)
			}
		}
		if len(got.body) == 0 {
			continue
		}
		schema, _, _ := c.schema(at(op.bodyContent(), "application/json", "schema").(node))
		if at(schema, "properties", "workspaceId") == nil {
			continue
		}
		var body node
		_ = json.Unmarshal(got.body, &body)
		want := any(nil)
		if slices.Contains(list(schema["required"]), any("workspaceId")) {
			want = "ws_default"
		}
		if body["workspaceId"] != want {
			t.Errorf("%s sent the workspace %v in its body, want %v", op.id, body["workspaceId"], want)
		}
	}
}

func clearWorkspace(args []reflect.Value) {
	for i, arg := range args {
		if arg.Kind() != reflect.Struct {
			continue
		}
		if field := arg.FieldByName("WorkspaceID"); field.IsValid() {
			copied := reflect.New(arg.Type()).Elem()
			copied.Set(arg)
			copied.FieldByName("WorkspaceID").SetZero()
			args[i] = copied
		}
	}
}

// A call that needs a workspace and has none is refused before it is sent, and says how to name one.
func TestACallThatNeedsAWorkspaceAndHasNoneIsNotSent(t *testing.T) {
	c := loadContract(t)
	refused := 0
	for _, op := range c.operations() {
		needs := slices.ContainsFunc(op.parameters("query"), func(p node) bool {
			return p["name"] == "workspaceId" && p["required"] == true
		})
		if body, ok := at(op.bodyContent(), "application/json", "schema").(node); ok {
			schema, _, _ := c.schema(body)
			needs = needs || slices.Contains(list(schema["required"]), any("workspaceId"))
		}
		client, requests := op.serve(t, nil)
		m, ok := method(client, op.id)
		if !needs || !ok {
			continue
		}
		refused++
		args := c.arguments(t, op, m, pathID, false)
		clearWorkspace(args)
		_, err := outcome(m.Call(args))
		if err == nil || !strings.Contains(err.Error(), "WithWorkspaceID") || len(requests()) != 0 {
			t.Errorf("%s without a workspace: err %v, want a refusal before it is sent", op.id, err)
		}
	}
	if refused < 20 {
		t.Fatalf("found %d operations that need a workspace", refused)
	}
}

type unreadable struct{}

func (unreadable) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestAnUploadWhoseFileCannotBeReadIsNotSent(t *testing.T) {
	c, got := testClient(t)
	files := []UploadFile{{Name: "costs.csv", Content: unreadable{}}}
	_, err := c.UploadCustomCosts(context.Background(), "prv_1", files)
	if !errors.Is(err, io.ErrUnexpectedEOF) || !strings.Contains(err.Error(), "costs.csv") || len(*got) != 0 {
		t.Fatalf("err %v after %d requests, want the file's read error", err, len(*got))
	}
}
