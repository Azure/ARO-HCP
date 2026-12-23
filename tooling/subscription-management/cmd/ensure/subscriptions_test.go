// Copyright 2026 Microsoft Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package ensure

import (
	"reflect"
	"testing"
)

func TestParseSubscriptions(t *testing.T) {
	got, err := parseSubscriptions(" a=First (EA),b=Second , a=dup,,")
	if err != nil {
		t.Fatal(err)
	}
	want := []Subscription{{"a", "First (EA)"}, {"b", "Second"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
	for _, bad := range []string{"a", "a=", "=n"} {
		if _, err := parseSubscriptions(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestParseSubscriptionsLowercasesIDs(t *testing.T) {
	got, err := parseSubscriptions("AAAA-BBBB=First,aaaa-bbbb=Dup,CCCC=Second")
	if err != nil {
		t.Fatal(err)
	}
	want := []Subscription{{"aaaa-bbbb", "First"}, {"cccc", "Second"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
