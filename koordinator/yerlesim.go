package koordinator

import (
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sync"

	"vektordeposu/vektor"
)

// Yerlesim, kayıtların hangi düğümlerde saklanacağına karar veren ve kayıtları
// o düğümlerden geri toplayan katmandır. İstemci sunucusu (sunucu.go) yalnızca
// bu arayüzü kullanmaktadır; kume.conf'taki YERLESIM değeriyle seçilmektedir:
//
//	YERLESIM=basit   BasitYerlesim (basit_yerlesim.go): hazır, geçici
//	YERLESIM=shard   ShardYerlesim (aşağıda): ★ sizin yazacağınız
type Yerlesim interface {
	Ekle(ctx context.Context, id uint64, metin string, v []byte) error
	Getir(ctx context.Context, id uint64) (string, error)
	Sor(ctx context.Context, v []byte, k int) (sonuclar []vektor.Sonuc, cevapVeren, sorgulanan int, err error)
	Toplam() int
}

var (
	ErrVar           = errors.New("VAR")
	ErrYetersizKopya = errors.New("YETERSIZ_KOPYA")
	ErrBulunamadi    = errors.New("NOT_FOUND")
	ErrErisilemez    = errors.New("ERISILEMEZ")
	ErrYapilmadi     = errors.New("henüz yazılmadı")
)

// katalog.log ikili kayıt biçimi (LittleEndian):
// [id: 8 byte][kopyaSayisi: 4 byte][dugumIDleri: kopyaSayisi * 4 byte][crc32: 4 byte]
const katalogDosyaAdi = "katalog.log"

type ShardYerlesim struct {
	kume  *Kume
	kopya int    // R
	veri  string // katalog.log'un klasörü

	mu      sync.RWMutex
	katalog map[uint64][]uint32 // id -> kaydı tutan düğüm ID'leri
	ucusta  map[uint64]bool     // aynı anda Ekle yapılan id'ler (eşzamanlı koruma)
	dosya   *os.File            // katalog.log dosya tanımlayıcısı
}

// YeniShardYerlesim, katalog.log dosyasını açar, çökme sonrası bozuk kuyruğu
// temizleyip sağlam kayıtları belleğe yükler ve yerleşimi hazırlar.
func YeniShardYerlesim(kume *Kume, kopya int, veri string) (*ShardYerlesim, error) {
	if err := os.MkdirAll(veri, 0755); err != nil {
		return nil, err
	}

	yol := filepath.Join(veri, katalogDosyaAdi)
	f, err := os.OpenFile(yol, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return nil, err
	}

	y := &ShardYerlesim{
		kume:    kume,
		kopya:   kopya,
		veri:    veri,
		katalog: make(map[uint64][]uint32),
		ucusta:  make(map[uint64]bool),
		dosya:   f,
	}

	if err := y.katalogYukle(); err != nil {
		_ = f.Close()
		return nil, err
	}

	return y, nil
}

// katalogYukle, katalog.log dosyasını baştan sona okuyup CRC32 doğrular.
// Yarım kalmış veya bozuk bir kayıtla karşılaşırsa dosyayı oradan keser (truncate).
func (y *ShardYerlesim) katalogYukle() error {
	var ofset int64 = 0
	var baslik [12]byte // id (8) + kopyaSayisi (4)

	for {
		_, err := y.dosya.ReadAt(baslik[:], ofset)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				// Dosya sonunda eksik başlık kalmışsa kes
				if err == io.ErrUnexpectedEOF {
					return y.dosyayiKes(ofset)
				}
				return nil
			}
			return err
		}

		id := binary.LittleEndian.Uint64(baslik[0:8])
		sayi := binary.LittleEndian.Uint32(baslik[8:12])
		// Mantıksız derecede büyük sayı gelirse bozuk kayıt kabul et
		if sayi > 1024 {
			return y.dosyayiKes(ofset)
		}

		govdeUzunluk := int(sayi) * 4
		toplamKuyruk := govdeUzunluk + 4 // dugumIDleri + crc32
		kuyruk := make([]byte, toplamKuyruk)

		_, err = y.dosya.ReadAt(kuyruk, ofset+12)
		if err != nil {
			// Eksik yazılmış son kayıt -> oradan kes
			return y.dosyayiKes(ofset)
		}

		kayitliCRC := binary.LittleEndian.Uint32(kuyruk[govdeUzunluk:])

		// CRC32 hesapla (başlık + düğüm ID'leri)
		h := crc32.NewIEEE()
		_, _ = h.Write(baslik[:])
		_, _ = h.Write(kuyruk[:govdeUzunluk])
		if h.Sum32() != kayitliCRC {
			// Bozuk kayıt -> oradan kes
			return y.dosyayiKes(ofset)
		}

		dugumler := make([]uint32, sayi)
		for i := uint32(0); i < sayi; i++ {
			dugumler[i] = binary.LittleEndian.Uint32(kuyruk[i*4 : (i+1)*4])
		}

		y.katalog[id] = dugumler
		ofset += int64(12 + toplamKuyruk)
	}
}

// dosyayiKes, yarım veya bozuk kuyruğu diskten temizler ve imleci sona alır.
func (y *ShardYerlesim) dosyayiKes(ofset int64) error {
	if err := y.dosya.Truncate(ofset); err != nil {
		return err
	}
	if err := y.dosya.Sync(); err != nil {
		return err
	}
	_, err := y.dosya.Seek(ofset, io.SeekStart)
	return err
}

// katalogEkle, onaylanmış kaydı katalog.log'a ekler, fsync ile diske yazar
// ve bellekteki katalog haritasını günceller.
func (y *ShardYerlesim) katalogEkle(id uint64, dugumler []uint32) error {
	govdeUzunluk := len(dugumler) * 4
	buf := make([]byte, 12+govdeUzunluk+4)

	binary.LittleEndian.PutUint64(buf[0:8], id)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(len(dugumler)))
	for i, d := range dugumler {
		binary.LittleEndian.PutUint32(buf[12+i*4:12+(i+1)*4], d)
	}

	crc := crc32.ChecksumIEEE(buf[:12+govdeUzunluk])
	binary.LittleEndian.PutUint32(buf[12+govdeUzunluk:], crc)

	// Dosyanın sonuna yaz ve fsync yap ("OK bir sözdür")
	if _, err := y.dosya.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	if _, err := y.dosya.Write(buf); err != nil {
		return err
	}
	if err := y.dosya.Sync(); err != nil {
		return err
	}

	kopyaDugumler := make([]uint32, len(dugumler))
	copy(kopyaDugumler, dugumler)

	y.mu.Lock()
	y.katalog[id] = kopyaDugumler
	y.mu.Unlock()
	return nil
}

// eklemeBaslat, aynı id için eşzamanlı iki Ekle gelirse yalnızca birine izin verir.
func (y *ShardYerlesim) eklemeBaslat(id uint64) error {
	y.mu.Lock()
	defer y.mu.Unlock()

	if _, varMi := y.katalog[id]; varMi {
		return ErrVar
	}
	if y.ucusta[id] {
		return ErrVar
	}
	y.ucusta[id] = true
	return nil
}

// eklemeBitir, eşzamanlı işlem kilidini bırakır.
func (y *ShardYerlesim) eklemeBitir(id uint64) {
	y.mu.Lock()
	delete(y.ucusta, id)
	y.mu.Unlock()
}

// KatalogdaVarMi, id katalogda varsa true ve kopya düğüm ID'lerini döner.
// (Sor ve Getir adımlarında katalogda olmayan kayıtları elemek için kullanılır.)
func (y *ShardYerlesim) KatalogdaVarMi(id uint64) ([]uint32, bool) {
	y.mu.RLock()
	defer y.mu.RUnlock()

	dugumler, ok := y.katalog[id]
	if !ok {
		return nil, false
	}
	kopya := make([]uint32, len(dugumler))
	copy(kopya, dugumler)
	return kopya, true
}

func (y *ShardYerlesim) Ekle(ctx context.Context, id uint64, metin string, v []byte) error {
	// 1. Eşzamanlı ADD ve tekrarlı ID kontrolü (Üye 3)
	if err := y.eklemeBaslat(id); err != nil {
		return err
	}
	defer y.eklemeBitir(id)

	// 2. TODO (Üye 2 - B1): Shard haritasına göre R düğüme paralel Kaydet isteği
	//    gönderilecek (3 sn timeout). Başarılı olan düğüm ID'leri onaylananDugumler
	//    dilimine eklenecek. R onay toplanamazsa ErrYetersizKopya dönecek.
	var onaylananDugumler []uint32
	if len(onaylananDugumler) < y.kopya {
		return ErrYetersizKopya
	}

	// 3. R onay alındıktan sonra katalog.log'a yaz -> fsync -> OK (Üye 3)
	return y.katalogEkle(id, onaylananDugumler)
}

func (y *ShardYerlesim) Getir(ctx context.Context, id uint64) (string, error) {
	// 1. Katalog kontrolü (Üye 3)
	_, ok := y.KatalogdaVarMi(id)
	if !ok {
		return "", ErrBulunamadi
	}

	// 2. TODO (Üye 2 - B1): Kopya düğümlerini (canlılar önce, 1 sn timeout)
	//    sırayla deneyip metni döndür; hiçbiri cevap vermezse ErrErisilemez.
	return "", ErrErisilemez
}

func (y *ShardYerlesim) Sor(ctx context.Context, v []byte, k int) ([]vektor.Sonuc, int, int, error) {
	// TODO (Üye 2 - B1): Tüm canlı düğümlere paralel Ara isteği (2 sn timeout),
	// aynı id'yi bir kez say, y.KatalogdaVarMi(id) false olanları ele, vektor.EnIyiK döndür.
	return nil, 0, 0, ErrYapilmadi
}

func (y *ShardYerlesim) Toplam() int {
	y.mu.RLock()
	defer y.mu.RUnlock()
	return len(y.katalog)
}
