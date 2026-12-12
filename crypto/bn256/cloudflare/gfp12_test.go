package bn256

import (
	"crypto/rand"
	"testing"
)

func randomGFp(t *testing.T) gfP {
	k, err := rand.Int(rand.Reader, P)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32)
	k.FillBytes(buf)

	var e gfP
	if err := e.Unmarshal(buf); err != nil {
		t.Fatal(err)
	}
	return e
}

func randomGFp2(t *testing.T) gfP2 {
	return gfP2{randomGFp(t), randomGFp(t)}
}

func randomGFp6(t *testing.T) gfP6 {
	return gfP6{randomGFp2(t), randomGFp2(t), randomGFp2(t)}
}

func randomGFp12(t *testing.T) gfP12 {
	return gfP12{randomGFp6(t), randomGFp6(t)}
}

// schoolbookMulGFp2 computes (xi+y)(x'i+y') = (xy'+x'y)i + (yy'-xx').
func schoolbookMulGFp2(a, b *gfP2) *gfP2 {
	e, t := &gfP2{}, &gfP{}
	gfpMul(&e.x, &a.x, &b.y)
	gfpMul(t, &b.x, &a.y)
	gfpAdd(&e.x, &e.x, t)

	gfpMul(&e.y, &a.y, &b.y)
	gfpMul(t, &a.x, &b.x)
	gfpSub(&e.y, &e.y, t)
	return e
}

// schoolbookMulGFp12 computes (xω+y)(x'ω+y') = (xy'+x'y)ω + (yy'+τxx').
func schoolbookMulGFp12(a, b *gfP12) *gfP12 {
	e := &gfP12{}
	t := (&gfP6{}).Mul(&b.x, &a.y)
	e.x.Mul(&a.x, &b.y).Add(&e.x, t)

	t.Mul(&a.x, &b.x).MulTau(t)
	e.y.Mul(&a.y, &b.y).Add(&e.y, t)
	return e
}

// Tests that gfP2 multiplication matches the schoolbook formula and is safe
// when the receiver aliases one or both of the operands.
func TestGFp2Mul(t *testing.T) {
	for i := 0; i < 100; i++ {
		a, b := randomGFp2(t), randomGFp2(t)

		want := schoolbookMulGFp2(&a, &b)
		if have := (&gfP2{}).Mul(&a, &b); *have != *want {
			t.Fatalf("mul mismatch: have %v, want %v", have, want)
		}
		if have := (&gfP2{}).Set(&a); *have.Mul(have, &b) != *want {
			t.Fatalf("mul mismatch (e == a): have %v, want %v", have, want)
		}
		if have := (&gfP2{}).Set(&b); *have.Mul(&a, have) != *want {
			t.Fatalf("mul mismatch (e == b): have %v, want %v", have, want)
		}
		want = schoolbookMulGFp2(&a, &a)
		if have := (&gfP2{}).Set(&a); *have.Mul(have, have) != *want {
			t.Fatalf("mul mismatch (e == a == b): have %v, want %v", have, want)
		}
	}
}

// Tests that gfP12 multiplication matches the schoolbook formula and is safe
// when the receiver aliases one or both of the operands.
func TestGFp12Mul(t *testing.T) {
	for i := 0; i < 100; i++ {
		a, b := randomGFp12(t), randomGFp12(t)

		want := schoolbookMulGFp12(&a, &b)
		if have := (&gfP12{}).Mul(&a, &b); *have != *want {
			t.Fatalf("mul mismatch: have %v, want %v", have, want)
		}
		if have := (&gfP12{}).Set(&a); *have.Mul(have, &b) != *want {
			t.Fatalf("mul mismatch (e == a): have %v, want %v", have, want)
		}
		if have := (&gfP12{}).Set(&b); *have.Mul(&a, have) != *want {
			t.Fatalf("mul mismatch (e == b): have %v, want %v", have, want)
		}
		want = schoolbookMulGFp12(&a, &a)
		if have := (&gfP12{}).Set(&a); *have.Mul(have, have) != *want {
			t.Fatalf("mul mismatch (e == a == b): have %v, want %v", have, want)
		}
	}
}

func BenchmarkGFp2Mul(b *testing.B) {
	x, y := &gfP2{*newGFp(3), *newGFp(5)}, &gfP2{*newGFp(7), *newGFp(11)}
	e := &gfP2{}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		e.Mul(x, y)
	}
}

func BenchmarkGFp12Mul(b *testing.B) {
	x := &gfP12{}
	x.x.x = gfP2{*newGFp(3), *newGFp(5)}
	x.y.z = gfP2{*newGFp(7), *newGFp(11)}
	y := (&gfP12{}).Set(x)
	y.x.y = gfP2{*newGFp(13), *newGFp(17)}
	e := &gfP12{}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		e.Mul(x, y)
	}
}
