package list

import (
	"fmt"
	"testing"
)

func TestNew1(t *testing.T) {
	rob := NewROBuffer(10, 1, 20)
	rob.Set(1, 1)
	rob.Set(1, 1)
	err := rob.Set(10, 10)
	if err != nil {
		fmt.Println(err)
	}
	err = rob.Set(11, 11)
	if err != nil {
		fmt.Println(err)
	}
	err = rob.Set(13, 13)
	if err != nil {
		fmt.Println(err)
	}
	err = rob.Set(19, 19)
	if err != nil {
		fmt.Println(err)
	}

	fmt.Println(rob.size)
	for e := rob.FrontInter(); e != nil; e = e.Next() {
		fmt.Println(e.Value)
	}

	err, d := rob.Front()
	if err != nil {
		fmt.Println(err)
	}
	fmt.Println(d)
	rob.PopFront()

	err, _ = rob.Front()
	if err != nil {
		fmt.Println(err)
	}

	rob.Set(2, 2)
	rob.Set(3, 3)
	rob.Set(4, 4)
	rob.Set(5, 5)
	rob.Set(6, 6)
	rob.Set(7, 7)
	rob.Set(8, 8)
	rob.Set(9, 9)
	err = rob.Set(10, 10)
	if err != nil {
		fmt.Println(err)
	}
	err = rob.Set(11, 11)
	if err != nil {
		fmt.Println(err)
	}
	err = rob.Set(12, 12)
	if err != nil {
		fmt.Println(err)
	}

	err, _ = rob.Front()
	if err != nil {
		fmt.Println(err)
	}
	fmt.Println(d)
	rob.PopFront()
	err = rob.Set(12, 12)
	if err != nil {
		fmt.Println(err)
	}

	fmt.Println(rob.size)
	fmt.Println("---")
	for i := 0; i < 100; i++ {
		err, d := rob.Front()
		if err != nil {
			fmt.Println(err)
		}
		fmt.Println(d)
		rob.PopFront()
		err = rob.Set((13+i)%20, (13+i)%20)
		if err != nil {
			fmt.Println(err)
		}
	}
	fmt.Println("---")
	for e := rob.FrontInter(); e != nil; e = e.Next() {
		fmt.Println(e.Value)
	}
	fmt.Println(rob.Full())
}

func TestNew2(t *testing.T) {
	rob := NewROBuffer(10, 1, 20)
	rob.Set(1, 1)
	err, d := rob.Get(1)
	if err != nil {
		fmt.Println(err)
	}
	fmt.Println(d)
	err, _ = rob.Get(11)
	if err != nil {
		fmt.Println(err)
	}
	err, d = rob.Get(2)
	if err != nil {
		fmt.Println(err)
	}
	fmt.Println(d)
	fmt.Println(rob.Full())
}

func TestNew3(t *testing.T) {
	rob := NewROBuffer(5, 0, 10)
	rob.Set(0, 0)
	rob.Set(1, 1)
	rob.Set(2, 2)
	rob.Set(3, 3)
	rob.Set(4, 4)
	fmt.Println(rob.Full())
	err := rob.Set(5, 5)
	fmt.Println(err)
}

func TestNew4(t *testing.T) {
	rob := NewROBuffer(5, 0, 10)
	id := 0
	index := 0
	for i := 0; i < 100; i++ {
		for rob.Size() < 5 {
			err := rob.Set(id, index)
			index++
			if err != nil {
				fmt.Println(err)
			}
			id++
			if id >= 10 {
				id = 0
			}
		}

		for !rob.Empty() {
			err, value := rob.Front()
			if err != nil {
				fmt.Println(err)
			}
			fmt.Println(value)
			err = rob.PopFront()
			if err != nil {
				fmt.Println(err)
			}
		}
	}
}

func TestNew5(t *testing.T) {
	for i := 0; i < 100; i++ {
		fmt.Printf("%d inrange %v isold %v\n", i,
			isIdInRange(0, 10, i, 100),
			isIdOld(0, 10, i, 100))
	}
}

func TestNew6(t *testing.T) {
	for i := 0; i < 100; i++ {
		fmt.Printf("%d inrange %v isold %v\n", i,
			isIdInRange(95, 10, i, 100),
			isIdOld(95, 10, i, 100))
	}
}

func TestNew7(t *testing.T) {
	for i := 0; i < 100; i++ {
		fmt.Printf("%d inrange %v isold %v\n", i,
			isIdInRange(55, 10, i, 100),
			isIdOld(55, 10, i, 100))
	}
}

func collectInterFromBegin(rob *ROBuffergo) []int {
	var got []int
	for e := rob.FrontInterFromBegin(); e != nil; e = e.Next() {
		got = append(got, e.Id())
	}
	return got
}

func TestROBufferFrontInterFromBeginEmpty(t *testing.T) {
	rob := NewROBuffer(5, 0, 10)
	if e := rob.FrontInterFromBegin(); e != nil {
		t.Fatalf("empty window should yield nil iterator, got id=%d", e.Id())
	}
}

func TestROBufferFrontInterFromBeginFilled(t *testing.T) {
	rob := NewROBuffer(5, 0, 10)
	for _, id := range []int{0, 1, 2, 3, 4} {
		if err := rob.Set(id, id*10); err != nil {
			t.Fatal(err)
		}
	}
	got := collectInterFromBegin(rob)
	want := []int{0, 1, 2, 3, 4}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
	e := rob.FrontInterFromBegin()
	if e.Id() != 0 || e.Value.(int) != 0 {
		t.Fatalf("first element id=%d value=%v", e.Id(), e.Value)
	}
}

func TestROBufferFrontInterFromBeginHoleAtBegin(t *testing.T) {
	// The begin slot is empty but later slots are filled. FrontInter gives
	// up; FrontInterFromBegin must still iterate the arrived slots.
	rob := NewROBuffer(5, 0, 10)
	if err := rob.Set(2, 20); err != nil {
		t.Fatal(err)
	}
	if err := rob.Set(3, 30); err != nil {
		t.Fatal(err)
	}
	if e := rob.FrontInter(); e != nil {
		t.Fatalf("FrontInter must be nil when begin is a hole, got id=%d", e.Id())
	}
	got := collectInterFromBegin(rob)
	want := []int{2, 3}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

func TestROBufferFrontInterFromBeginOnlyLastSlotFilled(t *testing.T) {
	// The physical slot right before begin must not be skipped.
	rob := NewROBuffer(5, 0, 10)
	if err := rob.Set(4, 40); err != nil {
		t.Fatal(err)
	}
	got := collectInterFromBegin(rob)
	if len(got) != 1 || got[0] != 4 {
		t.Fatalf("got %v want [4]", got)
	}
}

func TestROBufferFrontInterFromBeginAfterPop(t *testing.T) {
	rob := NewROBuffer(5, 0, 10)
	for _, id := range []int{0, 1, 2} {
		if err := rob.Set(id, id*10); err != nil {
			t.Fatal(err)
		}
	}
	if err := rob.PopFront(); err != nil {
		t.Fatal(err)
	}
	if err := rob.PopFront(); err != nil {
		t.Fatal(err)
	}
	// begin now expects id 2, which has arrived; the two reused slots are
	// holes for the future window.
	got := collectInterFromBegin(rob)
	want := []int{2}
	if len(got) != len(want) || got[0] != want[0] {
		t.Fatalf("got %v want %v", got, want)
	}

	// After consuming id 2, begin expects id 3. Arrive 4 and 5 while 3 is
	// missing: begin is a hole and iteration must still reach 4, 5.
	if err := rob.PopFront(); err != nil {
		t.Fatal(err)
	}
	if err := rob.Set(4, 40); err != nil {
		t.Fatal(err)
	}
	if err := rob.Set(5, 50); err != nil {
		t.Fatal(err)
	}
	got = collectInterFromBegin(rob)
	want = []int{4, 5}
	if len(got) != len(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v want %v", got, want)
		}
	}
}

// Regression for Nightly Fuzz FuzzFrameMgrWireRecv crasher
// b5637213d1c60059: a negative Dataid reached ROBuffergo.Get, where the
// ring-offset computation produced a negative index and panicked.
// Get/Set must reject negative ids cleanly instead.
func TestROBufferNegativeID(t *testing.T) {
	rob := NewROBuffer(16, 0, 64)
	if err := rob.Set(0, 0); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{-1, -9, -64, -1000, -2147483648} {
		if err, _ := rob.Get(id); err == nil {
			t.Fatalf("Get(%d) should fail", id)
		}
		if err := rob.Set(id, id); err == nil {
			t.Fatalf("Set(%d) should fail", id)
		}
	}
	if err, v := rob.Get(0); err != nil || v != 0 {
		t.Fatalf("Get(0) = %v, %v; want 0, nil", v, err)
	}
}

func isIdInRange(recvid int, windowsize int, id int, maxid int) bool {
	begin := recvid
	end := recvid + windowsize
	if end >= maxid {
		if id >= 0 && id < end-maxid {
			return true
		}
		end = maxid
	}
	if id >= begin && id < end {
		return true
	}
	return false
}

func isIdOld(recvid int, windowsize int, id int, maxid int) bool {
	begin := recvid - windowsize
	if begin < 0 {
		begin += maxid
	}
	end := recvid

	if begin < end {
		return id >= begin && id < end
	} else {
		return (id >= begin && id < maxid) || (id >= 0 && id < end)
	}
}
