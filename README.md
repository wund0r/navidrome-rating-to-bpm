# Write Navidrome ratings to the BPM tags

I have [Navidrome](https://navidrome.org/) serving and streaming my music - I have all my tracks rated with 1-5 stars. Sometimes I listen to music with [Lyrion](https://lyrion.org/) and I want to see ratings there. This program writes Navidrome user ratings to `BPM` tags so Lyrion can pick it up during the next rescan.

Setup:

- Install `Rescan Music Library` in Lyrion to automatically scan music library once a day
- Install `Ratings Light` plugin in Lyrion to import ratings from BPM tag

You can use this program by running a Docker container as a cron job

```sh
docker pull ghcr.io/wund0r/navidrome-rating-to-bpm

# you can also use -dry-run to check your setup and not touch the files
docker run --rm \
	-v /path/to/navidrome.db:/navidrome.db:ro \
	-v /srv/navidrome/data/music:/music \
	ghcr.io/wund0r/navidrome-rating-to-bpm -v \ # remove -v to get less verbose output
	-user-id {{ get this from your user page url in navidrome web-ui }}

```

