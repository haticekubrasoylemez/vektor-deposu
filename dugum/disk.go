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
	v, err := io.ReadAll(d.vektor)
	if err != nil {
		return err
	}
	gecerliVektor := (len(v) / vektorKayit) * vektorKayit

	// metin.dat'ta olmayan bir id varsa ondan sonrasını da kes (tutarlılık için).
	for j := 0; j < gecerliVektor; j += vektorKayit {
		id := le.Uint64(v[j:])
		yer, ok := metinler[id]
		if !ok {
			gecerliVektor = j
			break
		}
		d.kayitli[id] = yer
	}
	if int64(gecerliVektor) < int64(len(v)) {
		if err := d.vektor.Truncate(int64(gecerliVektor)); err != nil {
			return err
		}
		if err := d.vektor.Sync(); err != nil {
			return err
		}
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
