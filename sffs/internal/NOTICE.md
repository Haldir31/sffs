# Code repris d'Ether

`yenc/`, `nzb/`, `archive/`, `par2/` et `nntptest/` (ainsi que `../third_party/rardecode`)
viennent d'Ether (github.com/braedonsaunders/ether, `internal/…` et `third_party/rardecode`),
sous licence GNU GPL v3 (`LICENSE-ETHER-GPL3`). Modifications pour sffs :

- chemins d'import `sffs/internal/…` ;
- `archive` : `OpenRARMemberPassword` (décodage d'une archive RAR compressée et chiffrée) ;
  jeux de test LZMA déplacés dans `archive/testdata/solid` ;
- `nntptest` : retrait de la dépendance à la configuration d'Ether.

Les licences propres aux parties tierces sont gardées à côté du code
(`archive/RAR_CRYPTO_LICENSE`, `archive/SEVENZIP_CRYPTO_LICENSE`, `third_party/rardecode`).

`usenetfs/` (connexions NNTP, lecture par article, analyse des releases, extraction) est écrit
pour sffs.
