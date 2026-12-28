package dugum

// DiskDepo: Görev A, 1. hafta.
//
//	metin.dat   [id: uint64][uzunluk: uint32][crc32: uint32][metin]
//	vektor.dat  [id: uint64][384 × float32]   (sabit 1544 bayt)

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"

	"vektordeposu/vektor"
)

const (
	vektorBoyu  = 384 * 4
	vektorKayit = 8 + vektorBoyu // 1544
	metinBaslik = 8 + 4 + 4
)

var _ Depo = (*DiskDepo)(nil)

// Yarım kaydın kesilip kurtarılması 2. haftanın işidir.
var errBozuk = errors.New("yarim veya bozuk kayit")

type konum struct {
	ofset   int64 // metnin metin.dat içindeki yeri
	uzunluk int
}

type DiskDepo struct {
	klasor        string
	mu            sync.RWMutex
	metin, vektor *os.File
	metinSon      int64
	kayitli       map[uint64]konum // yalnızca iki dosyada da bulunan kayıtlar
	hata          error            // yazma/fsync hatasından sonra yeni kayıt alınmaz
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
	return d, nil
}

// yukle: dosyaları okuyup hangi id'lerin kayıtlı olduğunu öğrenir
// (yeniden başlatmadan sonra da idempotentlik için).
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
	m, err := io.ReadAll(d.metin)
	if err != nil {
		return err
	}
	metinler := map[uint64]konum{}
	for i := 0; i < len(m); {
		if len(m)-i < metinBaslik {
			return errBozuk
		}
		n := int(le.Uint32(m[i+8:]))
		if n > len(m)-i-metinBaslik {
			return errBozuk
		}
		son := i + metinBaslik + n
		if crc32.ChecksumIEEE(m[i+metinBaslik:son]) != le.Uint32(m[i+12:]) {
			return errBozuk
		}
		metinler[le.Uint64(m[i:])] = konum{int64(i + metinBaslik), n}
		i = son
	}
	d.metinSon = int64(len(m))

	v, err := io.ReadAll(d.vektor)
	if err != nil {
		return err
	}
	if len(v)%vektorKayit != 0 {
		return errBozuk
	}
	for j := 0; j < len(v); j += vektorKayit {
		id := le.Uint64(v[j:])
		yer, ok := metinler[id]
		if !ok {
			return errBozuk
		}
		d.kayitli[id] = yer
	}
	return nil
}

// Kaydet: metin → fsync → vektör → fsync. nil dönerse kayıt kalıcıdır.
func (d *DiskDepo) Kaydet(id uint64, metin string, v []byte) error {
	if len(v) != vektorBoyu {
		return fmt.Errorf("vektor %d bayt, beklenen %d", len(v), vektorBoyu)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hata != nil {
		return d.hata
	}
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
	d.kayitli[id] = konum{d.metinSon + metinBaslik, len(metin)}
	d.metinSon += int64(len(m))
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

// Ara: 2. haftada mmap ile yazılacak.
func (d *DiskDepo) Ara(sorgu []float32, k int) ([]vektor.Sonuc, error) {
	return nil, ErrYapilmadi
}

func (d *DiskDepo) Sayi() int {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return len(d.kayitli)
}

func (d *DiskDepo) Kapat() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return errors.Join(d.metin.Close(), d.vektor.Close())
}
