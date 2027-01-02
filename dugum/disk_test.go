package dugum

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sync"
	"syscall"
	"testing"
	"time"

	"vektordeposu/vektor"
)

func TestDiskDepo(t *testing.T) {
	klasor := t.TempDir()
	ac := func() *DiskDepo {
		d, err := AcDiskDepo(klasor)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	boy := func(ad string) int64 {
		s, err := os.Stat(filepath.Join(klasor, ad))
		if err != nil {
			t.Fatal(err)
		}
		return s.Size()
	}
	v := make([]byte, vektorBoyu)

	d := ac()
	for _, id := range []uint64{1, 2, 1} {
		if err := d.Kaydet(id, "masal", v); err != nil {
			t.Fatal(err)
		}
	}
	d.Kapat()
	if boy("vektor.dat") != 2*vektorKayit || boy("metin.dat") != 2*(metinBaslik+5) {
		t.Fatal("dosya boyu yanlis")
	}

	d = ac()
	defer d.Kapat()
	if err := d.Kaydet(1, "masal", v); err != nil {
		t.Fatal(err)
	}
	if s, _, err := d.Getir(2); err != nil || s != "masal" || d.Sayi() != 2 || boy("vektor.dat") != 2*vektorKayit {
		t.Fatal("yeniden acilis hatali", s, err)
	}
}

func rastgele(r *rand.Rand) []float32 {
	v := make([]float32, vektor.Boyut)
	for i := range v {
		v[i] = r.Float32() - 0.5
	}
	return v
}

// Disk araması bellek aramasıyla aynı sonucu vermeli; eşleme büyürken de.
func TestAra(t *testing.T) {
	klasor := t.TempDir()
	d, err := AcDiskDepo(klasor)
	if err != nil {
		t.Fatal(err)
	}
	if s, err := d.Ara(make([]float32, vektor.Boyut), 3); err != nil || len(s) != 0 {
		t.Fatal("bos depo", s, err)
	}
	// Büyümeyi sınamak için eşlemeyi küçült.
	syscall.Munmap(d.esleme)
	d.esleme, err = syscall.Mmap(int(d.vektor.Fd()), 0, 1<<16, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		t.Fatal(err)
	}
	b := YeniBellekDepo()
	r := rand.New(rand.NewSource(1))

	dur := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // yazarken eşzamanlı arama
		defer wg.Done()
		q := rastgele(rand.New(rand.NewSource(2)))
		for {
			select {
			case <-dur:
				return
			default:
			}
			if _, err := d.Ara(q, 5); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	for id := uint64(1); id <= 200; id++ {
		v := vektor.Kodla(rastgele(r))
		m := fmt.Sprint("cumle ", id)
		if err := d.Kaydet(id, m, v); err != nil {
			t.Fatal(err)
		}
		b.Kaydet(id, m, v)
	}
	close(dur)
	wg.Wait()

	q := rastgele(r)
	karsilastir := func() {
		x, err := d.Ara(q, 10)
		if err != nil {
			t.Fatal(err)
		}
		y, _ := b.Ara(q, 10)
		if !reflect.DeepEqual(x, y) {
			t.Fatal("sonuclar farkli", x, y)
		}
	}
	karsilastir()
	d.Kapat()
	if d, err = AcDiskDepo(klasor); err != nil {
		t.Fatal(err)
	}
	defer d.Kapat()
	karsilastir()
}

// M2: go test -run '^$' -bench M2 ./dugum/
func BenchmarkM2Fsync(b *testing.B) {
	d, err := AcDiskDepo(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer d.Kapat()
	v := make([]byte, vektorBoyu)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := d.Kaydet(uint64(i), "Bir varmis bir yokmus.", v); err != nil {
			b.Fatal(err)
		}
	}
}

// Aynı boyda iki write, fsync'siz.
func BenchmarkM2Fsyncsiz(b *testing.B) {
	f, err := os.Create(filepath.Join(b.TempDir(), "x"))
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	m := make([]byte, metinBaslik+len("Bir varmis bir yokmus."))
	v := make([]byte, vektorKayit)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := f.Write(m); err != nil {
			b.Fatal(err)
		}
		if _, err := f.Write(v); err != nil {
			b.Fatal(err)
		}
	}
}

// T5 ve M1: T5=1 go test -run T5 -v -timeout 30m ./dugum/
// 1.000.000 kayıt, ~1,5 GB. Yükleme fsync'siz, doğrudan dosyaya yapılır (ödev izin veriyor).
func TestT5M1(t *testing.T) {
	if os.Getenv("T5") == "" {
		t.Skip("T5=1 ile calistirin")
	}
	const n = 1_000_000
	klasor := t.TempDir()
	mf, err := os.Create(filepath.Join(klasor, "metin.dat"))
	if err != nil {
		t.Fatal(err)
	}
	vf, err := os.Create(filepath.Join(klasor, "vektor.dat"))
	if err != nil {
		t.Fatal(err)
	}
	mw, vw := bufio.NewWriterSize(mf, 1<<20), bufio.NewWriterSize(vf, 1<<20)
	r := rand.New(rand.NewSource(1))
	metin := []byte("Bir varmis bir yokmus.")
	m := make([]byte, metinBaslik+len(metin))
	binary.LittleEndian.PutUint32(m[8:], uint32(len(metin)))
	binary.LittleEndian.PutUint32(m[12:], crc32.ChecksumIEEE(metin))
	copy(m[metinBaslik:], metin)
	havuz := make([][]byte, 1000) // rastgele vektör havuzu
	for i := range havuz {
		havuz[i] = vektor.Kodla(rastgele(r))
	}
	var id [8]byte
	for i := 0; i < n; i++ {
		binary.LittleEndian.PutUint64(id[:], uint64(i))
		copy(m, id[:])
		mw.Write(m)
		vw.Write(id[:])
		vw.Write(havuz[i%len(havuz)])
	}
	for _, err := range []error{mw.Flush(), vw.Flush(), mf.Sync(), vf.Sync(), mf.Close(), vf.Close()} {
		if err != nil {
			t.Fatal(err)
		}
	}

	d, err := AcDiskDepo(klasor)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Kapat()
	q := rastgele(r)
	olc := func(ad string, f func()) time.Duration {
		var once, sonra syscall.Rusage
		syscall.Getrusage(syscall.RUSAGE_SELF, &once)
		bas := time.Now()
		f()
		sure := time.Since(bas)
		syscall.Getrusage(syscall.RUSAGE_SELF, &sonra)
		t.Logf("%s: %v minor=%d major=%d", ad, sure, sonra.Minflt-once.Minflt, sonra.Majflt-once.Majflt)
		return sure
	}
	// read için tek tampon: her turda 1,5 GB yeniden ayrılmasın.
	veri := make([]byte, n*vektorKayit)
	for i := 1; i <= 3; i++ {
		olc("read", func() {
			f, err := os.Open(filepath.Join(klasor, "vektor.dat"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if _, err := io.ReadFull(f, veri); err != nil {
				t.Fatal(err)
			}
			d.tara(veri, q, 10)
		})
	}
	veri = nil
	runtime.GC()
	d.Ara(q, 10) // önbelleği ve sayfa tablosunu ısıt
	for i := 1; i <= 3; i++ {
		sure := olc("mmap", func() {
			if s, err := d.Ara(q, 10); err != nil || len(s) != 10 {
				t.Fatal(len(s), err)
			}
		})
		if sure > 2*time.Second {
			t.Error("T5 KALDI: 2 saniyeyi asti")
		}
	}
}
