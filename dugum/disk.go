package dugum

// DiskDepo: Görev A.
//
//	metin.dat   [id: uint64][uzunluk: uint32][crc32: uint32][metin]
//	vektor.dat  [id: uint64][384 × float32]   (sabit 1544 bayt)

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"unsafe"

	"vektordeposu/vektor"
)

const (
	vektorBoyu  = 384 * 4
	vektorKayit = 8 + vektorBoyu // 1544
	metinBaslik = 8 + 4 + 4
	ilkEsleme   = 16 << 20 // eşleme bu boyla başlar, dolunca ikiye katlanır
)

var _ Depo = (*DiskDepo)(nil)

type konum struct {
	ofset   int64 // metnin metin.dat içindeki yeri
	uzunluk int
}

type DiskDepo struct {
	klasor        string
	yazma         sync.Mutex   // Kaydet çağrılarını sıraya sokar
	mu            sync.RWMutex // kayitli, esleme, kayitSayisi
	metin, vektor *os.File
	metinSon      int64            // yalnızca yazma kilidiyle değişir
	hata          error            // yazma/fsync hatasından sonra yeni kayıt alınmaz
	kayitli       map[uint64]konum // yalnızca iki dosyada da bulunan kayıtlar
	esleme        []byte           // mmap edilmiş vektor.dat
	kayitSayisi   int              // eşlemede okunmasına izin verilen kayıt sayısı
}

func AcDiskDepo(klasor string) (*DiskDepo, error) {
	if err := os.MkdirAll(klasor, 0o755); err != nil {
		return nil, err
	}
	const bayrak = os.O_RDWR | os.O_CREATE | os.O_APPEND
	m, err := os.OpenFile(filepath.Join(klasor, "metin.dat"), bayrak, 0o644)
	if err != nil {
		return nil, err
	}
	v, err := os.OpenFile(filepath.Join(klasor, "vektor.dat"), bayrak, 0o644)
	if err != nil {
		m.Close()
		return nil, err
	}
	d := &DiskDepo{klasor: klasor, metin: m, vektor: v, kayitli: map[uint64]konum{}}
	if err := d.yukle(); err != nil {
		d.Kapat()
		return nil, err
	}
	// Kurtarma bitti (kesmeler yapıldı), şimdi eşle.
	d.kayitSayisi = len(d.kayitli)
	if err := d.eslemeBuyut(int64(d.kayitSayisi) * vektorKayit); err != nil {
		d.Kapat()
		return nil, err
	}
	return d, nil
}

// yukle: açılışta kill -9 sonrası kurtarma yapar.
// Bozuk/yarım kuyruğu ftruncate ile keser, iki dosyada da bulunan kayıtları yükler.
func (d *DiskDepo) yukle() error {
	// Yeni oluşturulan dosyaların adları da kalıcı olsun.
	k, err := os.Open(d.klasor)
	if err != nil {
		return err
	}
	defer k.Close()
	if err := k.Sync(); err != nil {
		return err
	}

	le := binary.LittleEndian

	// 1. metin.dat: baştan oku, CRC32 doğrula, yarım/bozuk kuyruğu ftruncate ile kes.
	m, err := io.ReadAll(d.metin)
	if err != nil {
		return err
	}
	metinler := map[uint64]konum{}
	gecerliMetin := 0
	for gecerliMetin < len(m) {
		if len(m)-gecerliMetin < metinBaslik {
			break // sondaki başlık yarım kalmış
		}
		n := int(le.Uint32(m[gecerliMetin+8:]))
		if n > len(m)-gecerliMetin-metinBaslik {
			break // sondaki metin yarım kalmış
		}
		son := gecerliMetin + metinBaslik + n
		if crc32.ChecksumIEEE(m[gecerliMetin+metinBaslik:son]) != le.Uint32(m[gecerliMetin+12:]) {
			break // CRC tutmuyor, kayıt bozuk
		}
		id := le.Uint64(m[gecerliMetin:])
		metinler[id] = konum{int64(gecerliMetin + metinBaslik), n}
		gecerliMetin = son
	}
	if int64(gecerliMetin) < int64(len(m)) {
		if err := d.metin.Truncate(int64(gecerliMetin)); err != nil {
			return err
		}
		if err := d.metin.Sync(); err != nil {
			return err
		}
	}
	d.metinSon = int64(gecerliMetin)

	// 2. vektor.dat: boyut 1544'ün katı değilse yarım kuyruğu kes.
	// 1,5 GB'lık dosyayı belleğe almamak için kayıt kayıt okunur.
	bilgi, err := d.vektor.Stat()
	if err != nil {
		return err
	}
	r := bufio.NewReaderSize(d.vektor, 1<<20)
	kayit := make([]byte, vektorKayit)
	var gecerliVektor int64
	for gecerliVektor+vektorKayit <= bilgi.Size() {
		if _, err := io.ReadFull(r, kayit); err != nil {
			return err // okuma hatasında dosya kesilmez
		}
		id := le.Uint64(kayit)
		yer, ok := metinler[id]
		if !ok {
			break // metin.dat'ta olmayan id: buradan sonrası kesilir
		}
		d.kayitli[id] = yer
		gecerliVektor += vektorKayit
	}
	if gecerliVektor < bilgi.Size() {
		if err := d.vektor.Truncate(gecerliVektor); err != nil {
			return err
		}
		if err := d.vektor.Sync(); err != nil {
			return err
		}
	}
	return nil
}

// eslemeBuyut: eşleme en az "gereken" bayt olsun. Eşleme dosyadan büyük
// ayrılır; böylece her kayıtta yeniden mmap gerekmez. Dosya sonunun ötesine
// dokunulursa SIGBUS alınır, bu yüzden yalnızca kayitSayisi kadar okunur.
// Çağıran mu yazma kilidini tutar (ya da depo henüz paylaşılmamıştır).
func (d *DiskDepo) eslemeBuyut(gereken int64) error {
	if d.esleme != nil && gereken <= int64(len(d.esleme)) {
		return nil
	}
	boy := ilkEsleme
	for int64(boy) < gereken {
		boy *= 2
	}
	yeni, err := syscall.Mmap(int(d.vektor.Fd()), 0, boy, syscall.PROT_READ, syscall.MAP_SHARED)
	if err != nil {
		return fmt.Errorf("mmap: %w", err)
	}
	if d.esleme != nil {
		// Yazma kilidi bizde: eski eşlemeyi okuyan arama yok.
		if err := syscall.Munmap(d.esleme); err != nil {
			syscall.Munmap(yeni)
			return fmt.Errorf("munmap: %w", err)
		}
	}
	d.esleme = yeni
	return nil
}

// Kaydet: metin → fsync → vektör → fsync. nil dönerse kayıt kalıcıdır.
// Disk beklemeleri sırasında mu tutulmaz, aramalar durmaz.
func (d *DiskDepo) Kaydet(id uint64, metin string, v []byte) error {
	if len(v) != vektorBoyu {
		return fmt.Errorf("vektor %d bayt, beklenen %d", len(v), vektorBoyu)
	}
	d.yazma.Lock()
	defer d.yazma.Unlock()
	if d.hata != nil {
		return d.hata
	}
	// kayitli yalnızca Kaydet'te değişir; yazma kilidiyle okumak güvenlidir.
	if _, var_ := d.kayitli[id]; var_ {
		return nil
	}

	le := binary.LittleEndian
	m := make([]byte, metinBaslik+len(metin))
	le.PutUint64(m, id)
	le.PutUint32(m[8:], uint32(len(metin)))
	le.PutUint32(m[12:], crc32.ChecksumIEEE([]byte(metin)))
	copy(m[metinBaslik:], metin)

	kayit := make([]byte, vektorKayit)
	le.PutUint64(kayit, id)
	copy(kayit[8:], v)

	if err := yazVeSync(d.metin, m); err != nil {
		d.hata = err
		return err
	}
	if err := yazVeSync(d.vektor, kayit); err != nil {
		d.hata = err
		return err
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.eslemeBuyut(int64(d.kayitSayisi+1) * vektorKayit); err != nil {
		d.hata = err
		return err
	}
	d.kayitli[id] = konum{d.metinSon + metinBaslik, len(metin)}
	d.metinSon += int64(len(m))
	d.kayitSayisi++
	return nil
}

func yazVeSync(f *os.File, b []byte) error {
	if _, err := f.Write(b); err != nil {
		return err
	}
	return f.Sync()
}

func (d *DiskDepo) Getir(id uint64) (string, bool, error) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.metinOku(id)
}

// metinOku: metni pread ile okur. Çağıran mu'yu tutar.
func (d *DiskDepo) metinOku(id uint64) (string, bool, error) {
	yer, ok := d.kayitli[id]
	if !ok {
		return "", false, nil
	}
	b := make([]byte, yer.uzunluk)
	if _, err := d.metin.ReadAt(b, yer.ofset); err != nil {
		return "", false, err
	}
	return string(b), true, nil
}

// Ara: mmap edilmiş vektor.dat üzerinde brute-force iç çarpım.
// Vektörler kopyalanmaz; 1544 4'ün katı olduğu için float32 hizası korunur.
// Makinenin little-endian olduğu varsayılır (amd64, arm64).
func (d *DiskDepo) Ara(sorgu []float32, k int) ([]vektor.Sonuc, error) {
	if len(sorgu) != vektor.Boyut {
		return nil, vektor.ErrBoyut
	}
	if k <= 0 {
		return nil, nil
	}
	d.mu.RLock()
	defer d.mu.RUnlock()

	s := d.tara(d.esleme[:d.kayitSayisi*vektorKayit], sorgu, k)
	for i := range s {
		m, _, err := d.metinOku(s[i].ID)
		if err != nil {
			return nil, err
		}
		s[i].Metin = m
	}
	return s, nil
}

func (d *DiskDepo) Sayi() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.kayitli)
}

func (d *DiskDepo) Kapat() error {
	d.yazma.Lock()
	defer d.yazma.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	var err error
	if d.esleme != nil {
		err = syscall.Munmap(d.esleme)
		d.esleme = nil
	}
	d.kayitSayisi = 0
	d.kayitli = map[uint64]konum{}
	d.hata = errors.New("depo kapali")
	return errors.Join(err, d.metin.Close(), d.vektor.Close())
}

// tara: veri içindeki 1544 baytlık kayıtları dolaşıp en iyi k tanesini döndürür.
// Bütün sonuçları biriktirip sıralamamak için aday listesi ara ara kırpılır.
func (d *DiskDepo) tara(veri []byte, sorgu []float32, k int) []vektor.Sonuc {
	sinir := max(4096, 2*min(k, len(veri)/vektorKayit))
	var s []vektor.Sonuc
	for o := 0; o+vektorKayit <= len(veri); o += vektorKayit {
		r := veri[o : o+vektorKayit]
		v := unsafe.Slice((*float32)(unsafe.Pointer(&r[8])), vektor.Boyut)
		s = append(s, vektor.Sonuc{ID: binary.LittleEndian.Uint64(r), Skor: vektor.IcCarpim(sorgu, v)})
		if len(s) >= sinir {
			s = vektor.EnIyiK(s, k)
		}
	}
	return vektor.EnIyiK(s, k)
}

