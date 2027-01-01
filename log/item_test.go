package log

import (
	"reflect"
	"testing"
)

func TestItems(t *testing.T) {
	for _, c := range []struct{ in, want Body }{
		{&User{Text: "hello"}, &User{Item: testItem, Text: "hello"}},
		{&Answer{Ask: testAsk, Verdict: VerdictYes, By: ByPerson}, &Answer{Ask: testAsk, Item: testItem, Verdict: VerdictYes, By: ByPerson}},
		{&Compact{Summary: "s", Reset: true}, &Compact{Summary: "s", Reset: true, Item: testItem}},
		{&Model{Model: "m", Window: 9}, &Model{Model: "m", Window: 9, Item: testItem}},
		{&Signal{Signal: SignalStop, Who: "p"}, &Signal{Item: testItem, Signal: SignalStop, Who: "p"}},
	} {
		data, err := MarshalItem(c.in)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ParseItem(Item{ID: testItem, Data: data})
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s came back as %+v, %v", data, got, err)
		}
	}
	for _, b := range []Body{
		&Compact{Summary: "s"}, &Compact{Reset: true}, &Compact{Reset: true, Summary: "s", From: 2, To: 3}, &Compact{Reset: true, Summary: "s", Item: testItem},
		&Model{}, &Model{Model: "m", Ignored: true}, &Model{Model: "m", Tokens: 1}, &Model{Model: "m", Item: testItem},
		&End{}, &User{}, &User{Item: testItem, Text: "x"},
		&Answer{Ask: testAsk, Verdict: VerdictNo, By: ByTimeout}, &Answer{Ask: testAsk, Verdict: VerdictNo, By: ByPerson, Ignored: true},
	} {
		if data, err := MarshalItem(b); err == nil {
			t.Errorf("%s was written", data)
		}
	}
	for _, s := range []string{
		``, `{}`, `null`, `{"kind":"user"}`, `{"kind":"user","body":null}`, `{"kind":"user","body":{"text":""}}`,
		`{"kind":"user","body":{"text":"x","more":1}}`, `{"kind":"user","body":{"text":"x"},"more":1}`,
		`{"kind":"user","body":{"text":"x","item":"` + testItem + `"}}`, `{"kind":"end","body":{}}`, `{"kind":"later","body":{}}`,
	} {
		if b, err := ParseItem(Item{ID: testItem, Data: []byte(s)}); err == nil {
			t.Errorf("%s was read as %+v", s, b)
		}
	}
	if _, err := ParseItem(Item{ID: "sli_x", Data: []byte(`{"kind":"user","body":{"text":"x"}}`)}); err == nil {
		t.Error("an item with a wrong id was read")
	}
}

func TestMemoryKeeper(t *testing.T) {
	var k MemoryKeeper
	if _, known, err := k.Last(t.Context(), testRun); known || err != nil {
		t.Errorf("a new keeper knows a run, %v", err)
	}
	for _, seq := range []uint64{1, 9, 4} {
		if err := k.Note(t.Context(), testRun, seq); err != nil {
			t.Fatal(err)
		}
	}
	if seq, known, err := k.Last(t.Context(), testRun); seq != 9 || !known || err != nil {
		t.Errorf("got %d, %v, %v", seq, known, err)
	}
}
